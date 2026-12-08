package geoparser

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"
	"unique"

	"github.com/puzpuzpuz/xsync/v3"
	cachemodel "github.com/royalcat/rgeocache/cachesaver/model"
	"github.com/royalcat/rgeocache/geomodel"
	"github.com/royalcat/rgeocache/internal/bordertree"
	"github.com/royalcat/rgeocache/internal/idset"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/progress"
	"github.com/royalcat/rgeocache/internal/spool"
	"github.com/royalcat/rgeocache/internal/strtab"
	"golang.org/x/sync/errgroup"
)

type GeoGen struct {
	repo   osmrepo.Source
	config Config

	placeIndex  *bordertree.BorderTree[string]
	regionIndex *bordertree.BorderTree[string]

	localizationCache *xsync.MapOf[string, string]

	parsedWays           *idset.Set
	parsedWaysDupes      atomic.Uint64
	parsedRelations      *idset.Set
	parsedRelationsDupes atomic.Uint64
	seenNodes            atomic.Int64
	seenWays             atomic.Int64
	seenRelations        atomic.Int64

	// localizationConflicts counts official names that two relations translate
	// differently; the first relation in input order wins.
	localizationConflicts int

	// regions and countries are appended by the way/relation collector, in
	// input order, and read after it has finished.
	regions   []geomodel.Zone
	countries []geomodel.Zone

	log *slog.Logger
}

func NewGeoGen(repo osmrepo.Source, config Config) (*GeoGen, error) {
	return &GeoGen{
		repo:   repo,
		config: config,

		placeIndex:        bordertree.NewBorderTreeWithSelection[string](bordertree.Largest),
		regionIndex:       bordertree.NewBorderTreeWithSelection[string](bordertree.Smallest),
		localizationCache: xsync.NewMapOf[string, string](),

		parsedWays:      idset.New(),
		parsedRelations: idset.New(),

		regions:   []geomodel.Zone{},
		countries: []geomodel.Zone{},

		log: slog.Default(),
	}, nil
}

func (f *GeoGen) ResetCache() error {
	f.placeIndex = bordertree.NewBorderTreeWithSelection[string](bordertree.Largest)
	f.regionIndex = bordertree.NewBorderTreeWithSelection[string](bordertree.Smallest)
	f.localizationCache = xsync.NewMapOf[string, string]()
	runtime.GC()

	return nil
}

type ParseOutput struct {
	Format string
	Writer io.Writer
}

// ParseOSMData parses the OSM database into an on-disk spool and then writes
// every requested output from it. Only the v2 format is supported here; v1
// caches are produced by cachesaver.ConvertV2ToV1 from a finished v2 file.
//
// The spool directory defaults to a temporary directory that is removed when
// ParseOSMData returns. When config.SpoolDir is set it is used instead and is
// removed on success (kept on failure for inspection).
func (f *GeoGen) ParseOSMData(outputs []ParseOutput) error {
	for _, output := range outputs {
		if output.Format != "v2" {
			return &UnsupportedFormatError{Format: output.Format}
		}
	}

	spoolDir := f.config.SpoolDir
	temporary := false
	if spoolDir == "" {
		dir, err := os.MkdirTemp("", "rgeocache-spool-*")
		if err != nil {
			return err
		}
		spoolDir = dir
		temporary = true
	}
	success := false
	defer func() {
		if success || temporary {
			_ = os.RemoveAll(spoolDir)
		}
	}()

	if err := os.MkdirAll(spoolDir, 0o755); err != nil {
		return err
	}

	sp, err := spool.Create(spoolDir)
	if err != nil {
		return err
	}
	table := strtab.New()

	// Address nodes are collected into a spool of their own: they are read
	// concurrently with the ways, so their interleaving with the way points is
	// not deterministic. They are appended after the main spool below.
	nodeDir := filepath.Join(spoolDir, "nodes")
	nodeSp, err := spool.Create(nodeDir)
	if err != nil {
		_ = sp.Close()
		return err
	}
	nodeTable := strtab.New()

	wayItems := make(chan parseItem, 10)
	nodeItems := make(chan parseItem, 10)

	parseProgress := f.config.Progress.Group("parse")
	defer parseProgress.Done()

	var wg errgroup.Group
	wg.Go(func() error {
		return f.collectWorker(wayItems, sp, table, true)
	})
	wg.Go(func() error {
		return f.collectWorker(nodeItems, nodeSp, nodeTable, false)
	})
	wg.Go(func() error {
		defer close(wayItems)
		defer close(nodeItems)
		if err := f.fillRelCache(parseProgress); err != nil {
			return err
		}
		return f.parseDatabase(wayItems, nodeItems, parseProgress)
	})
	if err := wg.Wait(); err != nil {
		_ = sp.Close()
		_ = nodeSp.Close()
		return err
	}
	if err := nodeSp.Close(); err != nil {
		_ = sp.Close()
		return err
	}
	if err := sp.Close(); err != nil {
		return err
	}

	nodeReader, err := spool.Open(nodeDir)
	if err != nil {
		return err
	}
	appendProgress := parseProgress.Counter("append address nodes", int64(nodeReader.NumPoints()), progress.Count)
	if err := appendNodePoints(spoolDir, table, nodeReader, nodeTable, appendProgress); err != nil {
		return err
	}
	appendProgress.Done()
	nodeTable = nil
	if err := os.RemoveAll(nodeDir); err != nil {
		return err
	}
	parseProgress.Done()

	// The border trees and duplicate sets are parse-only and large. Release
	// them before the writer allocates its index arrays.
	// The lookup map is the bulk of the string table's RAM; the writer only
	// reads the table by id.
	table.Freeze()
	f.placeIndex = nil
	f.regionIndex = nil
	f.localizationCache = nil
	f.parsedWays = nil
	f.parsedRelations = nil
	runtime.GC()

	spoolReader, err := spool.Open(spoolDir)
	if err != nil {
		return err
	}

	f.config.DateCreated = cacheDateCreated(f.config.DateCreated, f.repo)
	meta := cachemodel.Metadata{
		Version:     f.config.Version,
		Locale:      f.config.PreferredLocalization,
		DateCreated: f.config.DateCreated.UTC(),
	}
	zones := f.buildZones()

	for _, output := range outputs {
		// The writer keeps several whole-cache index arrays live at once. A
		// lower GC target halves that headroom; the phases are I/O bound, so
		// the extra collections cost little.
		writeProgress := f.config.Progress.Group("write v2 cache")
		previous := debug.SetGCPercent(50)
		err := writeV2Output(spoolReader, table, zones, meta, output.Writer, spoolDir, writeProgress)
		debug.SetGCPercent(previous)
		writeProgress.Done()
		if err != nil {
			return err
		}
	}

	success = true
	return nil
}

// cacheDateCreated resolves the cache creation timestamp: an explicitly
// configured date wins, then the repository's own timestamp (for example the
// Postpass replication state), then the current time.
func cacheDateCreated(configured time.Time, repo osmrepo.Source) time.Time {
	if !configured.IsZero() {
		return configured
	}
	if source, ok := repo.(osmrepo.MetadataSource); ok {
		if date := source.Metadata().DateCreated; !date.IsZero() {
			return date
		}
	}
	return time.Now()
}

// UnsupportedFormatError is returned by ParseOSMData for formats it cannot
// stream from the spool.
type UnsupportedFormatError struct {
	Format string
}

func (e *UnsupportedFormatError) Error() string {
	return "geoparser: unsupported output format " + e.Format + " (v1 is produced by cachesaver.ConvertV2ToV1 from a v2 cache)"
}

func (f *GeoGen) buildZones() []cachemodel.Zone {
	zones := make([]cachemodel.Zone, 0, len(f.regions)+len(f.countries))
	for _, zone := range f.regions {
		zones = append(zones, cachemodel.Zone{
			Type:    cachemodel.ZoneRegion,
			Name:    unique.Make(zone.Name),
			Bounds:  zone.Bounds,
			Polygon: zone.Polygon,
		})
	}
	for _, zone := range f.countries {
		zones = append(zones, cachemodel.Zone{
			Type:    cachemodel.ZoneCountry,
			Name:    unique.Make(zone.Name),
			Bounds:  zone.Bounds,
			Polygon: zone.Polygon,
		})
	}
	return zones
}
