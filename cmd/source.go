package main

import (
	"io"
	"log/slog"

	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/osmrepo/overpass"
	"github.com/royalcat/rgeocache/internal/osmrepo/pbf"
	"github.com/royalcat/rgeocache/internal/osmrepo/postpass"
	"github.com/royalcat/rgeocache/internal/progress"
	"github.com/urfave/cli/v3"
	"golang.org/x/exp/mmap"
)

// preferredSourceLocale maps the generator's "official" default to the empty
// string the generator and the remote sources use.
func preferredSourceLocale(cmd *cli.Command) string {
	locale := cmd.String("preferred-localization")
	if locale == "official" {
		return ""
	}
	return locale
}

// sourceOptionsFromCommand gathers the generate source flags. It is shared by
// generation and tile planning so both validate and construct the same source.
func sourceOptionsFromCommand(cmd *cli.Command, locale string) sourceOptions {
	postpassFlags := make([]string, 0, 4)
	for _, name := range []string{"postpass-url", "postpass-page-size", "postpass-timeout", "postpass-max-retries"} {
		if cmd.IsSet(name) {
			postpassFlags = append(postpassFlags, name)
		}
	}
	overpassFlags := make([]string, 0, 8)
	for _, name := range []string{
		"overpass-url",
		"overpass-header",
		"overpass-timeout",
		"overpass-query-timeout",
		"overpass-maxsize",
		"overpass-max-retries",
		"overpass-zone-sample-grid",
		"overpass-zone-margin",
	} {
		if cmd.IsSet(name) {
			overpassFlags = append(overpassFlags, name)
		}
	}
	return sourceOptions{
		Inputs:                 cmd.StringSlice("input"),
		PostpassBBoxSet:        cmd.IsSet("postpass-bbox"),
		PostpassBBox:           cmd.String("postpass-bbox"),
		PostpassFlags:          postpassFlags,
		PostpassURL:            cmd.String("postpass-url"),
		PostpassPageSize:       cmd.Int("postpass-page-size"),
		PostpassTimeout:        cmd.Duration("postpass-timeout"),
		PostpassMaxRetries:     cmd.Int("postpass-max-retries"),
		OverpassBBoxSet:        cmd.IsSet("overpass-bbox"),
		OverpassBBox:           cmd.String("overpass-bbox"),
		OverpassFlags:          overpassFlags,
		OverpassURL:            cmd.String("overpass-url"),
		OverpassHeaders:        cmd.StringSlice("overpass-header"),
		OverpassTimeout:        cmd.Duration("overpass-timeout"),
		OverpassQueryTimeout:   cmd.Duration("overpass-query-timeout"),
		OverpassMaxSize:        cmd.Int64("overpass-maxsize"),
		OverpassMaxRetries:     cmd.Int("overpass-max-retries"),
		OverpassZoneSampleGrid: cmd.Int("overpass-zone-sample-grid"),
		OverpassZoneMargin:     cmd.Float64("overpass-zone-margin"),
		Locale:                 locale,
	}
}

// openSourceRepository constructs the raw source repository selected by plan.
// PBF inputs are memory-mapped read-only and stay open until the returned
// repository is closed. tracker receives the PBF open stage; it may be nil, as
// in tile planning, which only reads counts and writes neither spool nor cache.
func openSourceRepository(plan sourcePlan, cmd *cli.Command, tracker *progress.Tracker) (osmrepo.RawRepository, error) {
	log := slog.Default()
	switch {
	case plan.Postpass != nil:
		log.Info("Input source",
			"source", "postpass",
			"endpoint", endpointHost(plan.Postpass.URL),
			"bbox", plan.Postpass.BBox,
			"page_size", plan.Postpass.PageSize,
			"locale", plan.Postpass.Locale,
		)
		return postpass.New(*plan.Postpass)

	case plan.Overpass != nil:
		log.Info("Input source",
			"source", "overpass",
			"endpoint", endpointHost(plan.Overpass.URL),
			"headers", len(plan.Overpass.Headers),
			"bbox", plan.Overpass.BBox,
			"timeout", plan.Overpass.Timeout,
			"query_timeout", plan.Overpass.QueryTimeout,
			"maxsize", plan.Overpass.MaxSize,
			"zone_sample_grid", plan.Overpass.ZoneSampleGrid,
			"zone_margin", plan.Overpass.ZoneMarginDegrees,
			"locale", plan.Overpass.Locale,
		)
		return overpass.New(*plan.Overpass)
	}

	inputs := plan.Inputs
	log.Info("Input maps", "maps", inputs, "locale", plan.Locale)

	openStage := tracker.Counter("open OSM data", 0, progress.Bytes)
	inputsReaders := make([]io.ReaderAt, 0, len(inputs))
	files := make([]io.Closer, 0, len(inputs))
	var totalInputBytes int64
	for _, input := range inputs {
		file, err := mmap.Open(input)
		if err != nil {
			closeFiles(files)
			openStage.Fail(err)
			return nil, err
		}
		files = append(files, file)
		totalInputBytes += int64(file.Len())
		inputsReaders = append(inputsReaders, &countingReaderAt{ReaderAt: file, add: openStage.Add})
	}
	openStage.SetTotal(totalInputBytes)

	osmdb, err := osmpbfdb.OpenMultiDB(inputsReaders, osmpbfdb.Config{
		SkipInfo:  true,
		CacheType: osmpbfdb.CacheTypeWeak,

		CoordCacheBytes:  coordCacheBytes(cmd.Int("osm-cache-mb")),
		CoordCachePolicy: osmpbfdb.CoordCachePolicy(cmd.String("osm-cache-policy")),
	})
	if err != nil {
		closeFiles(files)
		openStage.Fail(err)
		return nil, err
	}
	openStage.Done()

	return &mappedRepository{Repository: pbf.New(osmdb, pbf.WithLocale(plan.Locale)), files: files}, nil
}

// projectedRepository returns raw itself when the source natively implements
// the projected osmrepo.Repository (the PBF, Postpass and Overpass sources do)
// and otherwise wraps it in a Projector. The returned repository owns raw's
// lifetime: closing it closes the source exactly once.
func projectedRepository(raw osmrepo.RawRepository, locale string) osmrepo.Repository {
	if projected, ok := raw.(osmrepo.Repository); ok {
		return projected
	}
	return osmrepo.NewProjector(raw, locale)
}

// mappedRepository closes the mmap files behind a PBF repository. It exposes
// both the raw interface used by tile planning and the projected interface
// used by generation; the embedded PBF repository implements both.
type mappedRepository struct {
	*pbf.Repository
	files []io.Closer
}

var (
	_ osmrepo.RawRepository = (*mappedRepository)(nil)
	_ osmrepo.Repository    = (*mappedRepository)(nil)
)

// Close closes the database first: it may still read through the mappings.
func (r *mappedRepository) Close() error {
	err := r.Repository.Close()
	for _, f := range r.files {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}

func closeFiles(files []io.Closer) {
	for _, f := range files {
		_ = f.Close()
	}
}
