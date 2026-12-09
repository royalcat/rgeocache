package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/cachesaver"
	savev2 "github.com/royalcat/rgeocache/cachesaver/save/v2"
	"github.com/royalcat/rgeocache/fgeocode"
	"github.com/royalcat/rgeocache/geocoder"
	"github.com/royalcat/rgeocache/geoparser"
	"github.com/royalcat/rgeocache/internal/diskcheck"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/osmrepo/overpass"
	"github.com/royalcat/rgeocache/internal/osmrepo/pbf"
	"github.com/royalcat/rgeocache/internal/osmrepo/postpass"
	"github.com/royalcat/rgeocache/internal/progress"
	"github.com/royalcat/rgeocache/internal/stats"
	"github.com/royalcat/rgeocache/internal/telemetry"
	"github.com/royalcat/rgeocache/server"
	"github.com/sirupsen/logrus"
	"golang.org/x/exp/mmap"

	_ "net/http/pprof"

	"github.com/urfave/cli/v3"
	_ "go.uber.org/automaxprocs"
)

func main() {
	app := &cli.Command{
		Name:                  "rgeocache",
		Description:           "Reverse geocoder with pregenerated cache",
		EnableShellCompletion: true,
		Commands: []*cli.Command{
			{
				Name:  "serve",
				Usage: "serve a rgeocache api",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:      "points",
						Aliases:   []string{"p"},
						Required:  true,
						TakesFile: true,
					},
					&cli.Float64Flag{
						Name:        "search-radius",
						Usage:       "search radius in degrees",
						DefaultText: "0.01",
					},
					&cli.Int64Flag{
						Name:        "points-per-thread",
						Usage:       "points per thread",
						DefaultText: "1000",
						Value:       1000,
					},
					&cli.StringFlag{
						Name:        "pprof.listen",
						DefaultText: "",
					},
					&cli.StringFlag{
						Name:  "listen",
						Value: ":8080",
					},
					&cli.BoolFlag{
						Name:        "fgeocode",
						Value:       true,
						Usage:       "enable forward (text) geocoding; the index is built in the background",
						DefaultText: "true",
					},
					&cli.StringFlag{
						Name:      "fgeocode-index",
						TakesFile: true,
						Usage:     "directory to persist the forward geocoding index in (reused until the cache changes); a temporary directory is used when empty",
					},
				},
				Action: serve,
			},
			{
				Name:    "generate",
				Aliases: []string{"g"},
				Usage:   "generates a rgeocache points data",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name: "output",
						Aliases: []string{
							"o",
							"points", "p", // legacy naming
						},
						Required:  false,
						TakesFile: true,
					},
					&cli.StringFlag{
						Name:      "output-v2",
						Aliases:   []string{"o-v2"},
						Required:  false,
						TakesFile: true,
					},
					&cli.StringSliceFlag{
						Name:      "input",
						Aliases:   []string{"i"},
						TakesFile: true,
						Usage:     "OSM PBF input files; mutually exclusive with --postpass-bbox and --overpass-bbox",
					},
					&cli.StringFlag{
						Name:  "postpass-bbox",
						Usage: "read OSM data from a Postpass endpoint inside minLon,minLat,maxLon,maxLat instead of PBF inputs",
					},
					&cli.StringFlag{
						Name:        "postpass-url",
						Value:       postpass.DefaultURL,
						DefaultText: postpass.DefaultURL,
						Usage:       "Postpass interpreter endpoint used with --postpass-bbox",
					},
					&cli.IntFlag{
						Name:        "postpass-page-size",
						Value:       postpass.DefaultPageSize,
						DefaultText: strconv.Itoa(postpass.DefaultPageSize),
						Usage:       "rows fetched per Postpass query",
					},
					&cli.DurationFlag{
						Name:        "postpass-timeout",
						Value:       postpass.DefaultTimeout,
						DefaultText: postpass.DefaultTimeout.String(),
						Usage:       "timeout of one Postpass HTTP request",
					},
					&cli.IntFlag{
						Name:        "postpass-max-retries",
						Value:       postpass.DefaultMaxRetries,
						DefaultText: strconv.Itoa(postpass.DefaultMaxRetries),
						Usage:       "retries of a retryable Postpass response",
					},
					&cli.StringFlag{
						Name:  "overpass-bbox",
						Usage: "read OSM data from an Overpass endpoint inside minLon,minLat,maxLon,maxLat instead of PBF inputs",
					},
					&cli.StringFlag{
						Name:  "overpass-url",
						Usage: "Overpass interpreter endpoint used with --overpass-bbox (required; the endpoint is caller-owned)",
					},
					&cli.StringSliceFlag{
						Name:  "overpass-header",
						Usage: "HTTP header for the Overpass endpoint in key:value form; repeatable (for example Authorization or X-Maps-Access-Token)",
					},
					&cli.DurationFlag{
						Name:        "overpass-timeout",
						Value:       overpass.DefaultTimeout,
						DefaultText: overpass.DefaultTimeout.String(),
						Usage:       "timeout of one Overpass HTTP request",
					},
					&cli.DurationFlag{
						Name:        "overpass-query-timeout",
						Value:       overpass.DefaultQueryTimeout,
						DefaultText: overpass.DefaultQueryTimeout.String(),
						Usage:       "Overpass QL [timeout:] budget",
					},
					&cli.Int64Flag{
						Name:        "overpass-maxsize",
						Value:       0,
						DefaultText: "0",
						Usage:       "Overpass QL [maxsize:] budget in bytes (0 omits the option)",
					},
					&cli.IntFlag{
						Name:        "overpass-max-retries",
						Value:       overpass.DefaultMaxRetries,
						DefaultText: strconv.Itoa(overpass.DefaultMaxRetries),
						Usage:       "retries of a retryable Overpass response",
					},
					&cli.IntFlag{
						Name:        "overpass-zone-sample-grid",
						Value:       overpass.DefaultZoneSampleGrid,
						DefaultText: strconv.Itoa(overpass.DefaultZoneSampleGrid),
						Usage:       "is_in sample points per bbox axis used to discover zones",
					},
					&cli.Float64Flag{
						Name:        "overpass-zone-margin",
						Value:       overpass.DefaultZoneMarginDegrees,
						DefaultText: strconv.FormatFloat(overpass.DefaultZoneMarginDegrees, 'f', -1, 64),
						Usage:       "degrees the place-relation discovery bbox is expanded by",
					},
					&cli.IntFlag{
						Name:        "threads",
						Aliases:     []string{"t"},
						DefaultText: "max",
					},
					&cli.IntFlag{
						Name:        "version",
						Aliases:     []string{},
						DefaultText: "1",
					},
					&cli.StringFlag{
						Name:        "preferred-localization",
						Aliases:     []string{"l"},
						DefaultText: "official",
						Value:       "official",
					},
					&cli.StringFlag{
						Name:        "pprof.listen",
						DefaultText: "",
					},
					&cli.BoolFlag{
						Name:        "pprof.profile",
						DefaultText: "",
					},
					&cli.BoolFlag{
						Name:        "pprof.heap",
						DefaultText: "",
					},
					&cli.StringFlag{
						Name:        "otel.endpoint",
						DefaultText: "",
					},
					&cli.StringFlag{
						Name:        "stats",
						Usage:       "Path to save runtime stats (enables stats collection when set)",
						DefaultText: "",
					},
					&cli.IntFlag{
						Name:        "stats.interval",
						Usage:       "Stats collection interval in milliseconds",
						Value:       60000,
						DefaultText: "60000",
					},
					&cli.StringFlag{
						Name:      "spool-dir",
						TakesFile: true,
						Usage:     "directory for the on-disk generation spool (defaults to <output-v2>.spool; removed on success)",
					},
					&cli.StringFlag{
						Name:        "v1-roads",
						Value:       string(cachesaver.V1RoadsMajor),
						DefaultText: "major",
						Usage:       "road points kept in the v1 cache: major (motorway..tertiary), all, none",
					},
					&cli.Float64Flag{
						Name:        "v1-road-spacing",
						Value:       cachesaver.V1RoadSpacingMeters,
						DefaultText: "150",
						Usage:       "thin v1 road points to one per street per this many metres (0 disables thinning)",
					},
					&cli.BoolFlag{
						Name:  "skip-disk-check",
						Usage: "do not check free disk space before generating",
					},
					&cli.IntFlag{
						Name:        "osm-cache-mb",
						DefaultText: "auto",
						Usage:       "memory budget in MiB of the node coordinate cache used to place way nodes (0 = 8% of the memory limit, between 128 MiB and 4 GiB; negative disables it)",
					},
					&cli.StringFlag{
						Name:  "osm-cache-policy",
						Value: string(osmpbfdb.CoordCachePolicyLRU),
						Usage: "admission policy of the node coordinate cache: lru or 2q (scan resistant; measured no better than lru)",
					},
					&cli.StringFlag{
						Name:  "date-created",
						Usage: "creation timestamp for the cache metadata (RFC3339); defaults to $SOURCE_DATE_EPOCH, then the current time. Pin it for a byte-reproducible cache",
					},
				},
				Action: generate,
			},
			{
				Name:  "convert",
				Usage: "convert a v2 cache into the legacy v1 format",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:      "points",
						Aliases:   []string{"p", "input"},
						Required:  true,
						TakesFile: true,
					},
					&cli.StringFlag{
						Name:      "output",
						Aliases:   []string{"o"},
						Required:  true,
						TakesFile: true,
					},
					&cli.StringFlag{
						Name:        "v1-roads",
						Value:       string(cachesaver.V1RoadsMajor),
						DefaultText: "major",
						Usage:       "road points kept in the v1 cache: major (motorway..tertiary), all, none",
					},
					&cli.Float64Flag{
						Name:        "v1-road-spacing",
						Value:       cachesaver.V1RoadSpacingMeters,
						DefaultText: "150",
						Usage:       "thin v1 road points to one per street per this many metres (0 disables thinning)",
					},
				},
				Action: convertV1,
			},
			{
				Name: "analyze",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:      "points",
						Aliases:   []string{"p"},
						Required:  true,
						TakesFile: true,
					},
				},
				Action: analyze,
			},
		},
	}

	if err := app.Run(context.Background(), os.Args); err != nil {
		stdlog.Fatal(err)
	}

}

func analyze(ctx context.Context, cmd *cli.Command) error {
	// log := slog.Default()
	// points :=
	return geocoder.PrintCacheSizeAnalysisForFile(cmd.String("points"))
}

func generate(ctx context.Context, cmd *cli.Command) error {
	if !cmd.IsSet("output") && !cmd.IsSet("output-v2") {
		return fmt.Errorf("either 'output' or 'output-v2' must be set")
	}

	telemetryClient, err := telemetry.Setup(ctx, "rgeocache", cmd.String("otel.endpoint"))
	if err != nil {
		return fmt.Errorf("error setting up telemetry: %w", err)
	}
	if telemetryClient != nil {
		defer telemetryClient.Shutdown(context.Background())
	}

	log := slog.Default()

	// Setup stats collection if enabled
	statsFile := cmd.String("stats")
	var statsCollector *stats.Collector
	if statsFile != "" {
		interval := time.Duration(cmd.Int("stats.interval")) * time.Millisecond
		var err error
		statsCollector, err = stats.NewCollector(interval)
		if err != nil {
			log.Warn("Failed to create stats collector", "error", err)
		} else {
			log.Info("Starting runtime stats collection", "interval", interval, "output", statsFile)
			statsCollector.Start()
			defer func() {
				runtimeStats := statsCollector.Stop()
				log.Info("Saving runtime stats", "file", statsFile,
					"elapsed", runtimeStats.ElapsedHuman,
					"peak_heap_mb", runtimeStats.Summary.PeakHeapAlloc/(1024*1024),
					"peak_rss_mb", runtimeStats.Summary.PeakProcessRSS/(1024*1024),
					"avg_cpu_percent", runtimeStats.Summary.AvgCPUPercent)
				if err := runtimeStats.SaveToFile(statsFile); err != nil {
					log.Error("Failed to save runtime stats", "error", err)
				}
			}()
		}
	}

	threads := cmd.Int("threads")
	if threads == 0 {
		threads = runtime.GOMAXPROCS(0)
	}
	log = log.With("threads", threads)
	progressTracker := progress.New("generating cache", progress.Options{Logger: log})
	defer progressTracker.Close()
	routeLogsToProgress(progressTracker)

	preferredLocalization := cmd.String("preferred-localization")
	if preferredLocalization == "official" {
		preferredLocalization = ""
	}

	version := cmd.Int("version")

	v1Path := normalizeCachePath(cmd.String("output"))
	v2Path := normalizeCachePath(cmd.String("output-v2"))
	if v1Path == "" && v2Path == "" {
		return fmt.Errorf("either 'output' or 'output-v2' must be set")
	}
	removeTempV2 := false
	if v2Path == "" {
		// v1 is produced from a v2 cache, so a v1-only request writes a
		// temporary v2 next to the output and removes it afterwards.
		v2Path = v1Path + ".v2.tmp.rgc"
		removeTempV2 = true
		defer func() { _ = os.Remove(v2Path) }()
	}
	spoolDir := cmd.String("spool-dir")
	if spoolDir == "" {
		// Default to disk next to the output: /tmp may be a memory-backed
		// filesystem, and the spool is one to ten gigabytes.
		spoolDir = v2Path + ".spool"
	}

	// Validate the v1 options before the (long) generation starts.
	v1Opts, err := v1ConvertOptions(cmd)
	if err != nil {
		return err
	}

	if pprofListen := cmd.String("pprof.listen"); pprofListen != "" {
		go func() {
			log.Info("Starting pprof server", "address", pprofListen)
			err := http.ListenAndServe(pprofListen, nil)
			if err != nil {
				log.Error("Error starting pprof server", "error", err)
			}
		}()
	}

	pprofHeap := cmd.Bool("pprof.heap")

	if cmd.Bool("pprof.profile") {
		f, err := os.OpenFile("profile.cpu.pprof", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			return fmt.Errorf("error creating pprof file: %w", err)
		}
		err = pprof.StartCPUProfile(f)
		if err != nil {
			return fmt.Errorf("error starting pprof: %w", err)
		}
		defer pprof.StopCPUProfile()
	}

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
	plan, err := selectSource(sourceOptions{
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
		Locale:                 preferredLocalization,
	})
	if err != nil {
		return err
	}

	log.Info("Tuning GC for bounded batch generation")
	err = tuneGC()
	if err != nil {
		log.Error("Error tuning gc", "error", err)
	}

	var repo osmrepo.Repository
	if plan.Postpass != nil {
		log.Info("Input source",
			"source", "postpass",
			"endpoint", endpointHost(plan.Postpass.URL),
			"bbox", plan.Postpass.BBox,
			"page_size", plan.Postpass.PageSize,
			"locale", plan.Postpass.Locale,
		)
		postpassRepo, err := postpass.New(*plan.Postpass)
		if err != nil {
			return err
		}
		repo = postpassRepo
	} else if plan.Overpass != nil {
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
		overpassRepo, err := overpass.New(*plan.Overpass)
		if err != nil {
			return err
		}
		repo = overpassRepo
	} else {
		inputs := plan.Inputs
		log.Info("Input maps", "maps", inputs)

		if !cmd.Bool("skip-disk-check") {
			if err := checkDiskSpace(log, inputs, spoolDir, v2Path); err != nil {
				return err
			}
		}

		inputsReaders := make([]io.ReaderAt, 0, len(inputs))
		openStage := progressTracker.Counter("open OSM data", 0, progress.Bytes)
		defer openStage.Done()
		var totalInputBytes int64
		for _, input := range inputs {
			file, err := mmap.Open(input)
			if err != nil {
				return err
			}
			defer file.Close()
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
		openStage.Done()
		if err != nil {
			return err
		}
		repo = pbf.New(osmdb)
	}
	defer func() { _ = repo.Close() }()

	cacheFormat := cmd.String("cache-format")
	if cacheFormat == "v2" {
		cacheFormat = "2"
	}

	config := geoparser.ConfigDefault()
	config.Threads = threads
	config.PreferredLocalization = preferredLocalization
	config.Version = uint32(version)
	config.SpoolDir = spoolDir
	config.Progress = progressTracker
	dateCreated, err := parseDateCreated(cmd.String("date-created"), os.Getenv("SOURCE_DATE_EPOCH"))
	if err != nil {
		return err
	}
	config.DateCreated = dateCreated

	geoGen, err := geoparser.NewGeoGen(repo, config)
	if err != nil {
		return fmt.Errorf("error creating geoGen: %w", err)
	}

	log.Info("Creating OSM cache")
	log.Info("Saving cache in v2 format", "path", v2Path)
	v2File, err := os.OpenFile(v2Path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, os.ModePerm)
	if err != nil {
		return err
	}
	err = geoGen.ParseOSMData([]geoparser.ParseOutput{{Format: "v2", Writer: v2File}})
	if closeErr := v2File.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("error parsing osm with error: %s", err.Error())
	}

	if pprofHeap {
		err := writeHeapProfile("profile")
		if err != nil {
			return fmt.Errorf("error writing heap profile: %s", err.Error())
		}
	}

	if v1Path != "" {
		debug.FreeOSMemory()
		log.Info("Converting cache to v1 format", "path", v1Path)
		convertStage := progressTracker.Group("convert to v1")
		v1Opts.Progress = convertStage
		v1File, err := os.OpenFile(v1Path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, os.ModePerm)
		if err != nil {
			return err
		}
		err = cachesaver.ConvertV2ToV1WithOptions(v2Path, v1File, v1Opts)
		convertStage.Done()
		if closeErr := v1File.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("error converting cache to v1: %w", err)
		}
	}

	if removeTempV2 {
		if err := os.Remove(v2Path); err != nil && !os.IsNotExist(err) {
			log.Warn("Failed to remove temporary v2 cache", "path", v2Path, "error", err)
		}
	}

	progressTracker.Close()
	log.Info("Complete")

	if telemetryClient != nil {
		err = telemetryClient.Flush(context.Background())
		if err != nil {
			log.Error("error flushing telemetry", "error", err)
		}
	}

	return nil
}

// parseDateCreated resolves the cache creation time: the flag (RFC3339) wins,
// then SOURCE_DATE_EPOCH (Unix seconds), and a zero time means "now".
func parseDateCreated(flag, epoch string) (time.Time, error) {
	if flag != "" {
		t, err := time.Parse(time.RFC3339, flag)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid --date-created %q: %w", flag, err)
		}
		return t, nil
	}
	if epoch != "" {
		sec, err := strconv.ParseInt(epoch, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid SOURCE_DATE_EPOCH %q: %w", epoch, err)
		}
		return time.Unix(sec, 0), nil
	}
	return time.Time{}, nil
}

// coordCacheBytes converts the --osm-cache-mb flag to a byte budget. Zero
// derives it from the soft memory limit (set by tuneGC), where the cache is a
// small share of what generation may use.
func coordCacheBytes(mb int) int64 {
	if mb != 0 {
		if mb < 0 {
			return -1
		}
		return int64(mb) << 20
	}
	const (
		minBytes = 128 << 20
		maxBytes = 4 << 30
	)
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		return minBytes
	}
	return min(max(limit/100*8, minBytes), maxBytes)
}

func writeHeapProfile(name string) error {
	f, err := os.Create(name + ".heap.pprof")
	if err != nil {
		stdlog.Fatal(err)
	}
	defer f.Close()
	return pprof.WriteHeapProfile(f)
}

func normalizeCachePath(path string) string {
	if path == "" {
		return ""
	}
	if !strings.HasSuffix(path, ".rgc") {
		return path + ".rgc"
	}
	return path
}

func convertV1(_ context.Context, cmd *cli.Command) error {
	opts, err := v1ConvertOptions(cmd)
	if err != nil {
		return err
	}
	log := slog.Default()
	progressTracker := progress.New("converting v1 cache", progress.Options{Logger: log})
	defer progressTracker.Close()
	routeLogsToProgress(progressTracker)
	opts.Progress = progressTracker.Group("convert to v1")

	out, err := os.OpenFile(cmd.String("output"), os.O_CREATE|os.O_TRUNC|os.O_RDWR, os.ModePerm)
	if err != nil {
		return err
	}
	err = cachesaver.ConvertV2ToV1WithOptions(cmd.String("points"), out, opts)
	opts.Progress.Done()
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	progressTracker.Close()
	return err
}

type countingReaderAt struct {
	io.ReaderAt
	add func(int64)
}

func (r *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	if n > 0 && r.add != nil {
		r.add(int64(n))
	}
	return n, err
}

// routeLogsToProgress makes console log output clear the live progress frame
// before writing a line. The default slog handler writes through the standard
// log package; logrus is used when OTLP logging is enabled.
func routeLogsToProgress(tracker *progress.Tracker) {
	if !tracker.TTY() {
		return
	}
	w := tracker.LogWriter()
	stdlog.SetOutput(w)
	logrus.SetOutput(w)
}

// v1ConvertOptions parses the v1 point-filter flags shared by generate and
// convert.
func v1ConvertOptions(cmd *cli.Command) (cachesaver.ConvertOptions, error) {
	spacing := cmd.Float64("v1-road-spacing")
	if spacing < 0 {
		return cachesaver.ConvertOptions{}, fmt.Errorf("v1-road-spacing must not be negative: %v", spacing)
	}
	roads := cachesaver.V1RoadMode(cmd.String("v1-roads"))
	switch roads {
	case cachesaver.V1RoadsMajor, cachesaver.V1RoadsAll, cachesaver.V1RoadsNone:
	default:
		return cachesaver.ConvertOptions{}, fmt.Errorf(
			"invalid v1-roads %q (want %q, %q or %q)",
			roads, cachesaver.V1RoadsMajor, cachesaver.V1RoadsAll, cachesaver.V1RoadsNone,
		)
	}
	return cachesaver.ConvertOptions{Roads: roads, RoadSpacingMeters: spacing}, nil
}

const defaultSearchRadius = 0.01

func serve(ctx context.Context, cmd *cli.Command) error {
	log := slog.Default()

	if pprofListen := cmd.String("pprof.listen"); pprofListen != "" {
		go func() {
			log.Info("Starting pprof server", "address", pprofListen)
			err := http.ListenAndServe(pprofListen, nil)
			if err != nil {
				log.Error("Error starting pprof server", "error", err)
			}
		}()
	}

	radius := cmd.Float64("search-radius")
	if radius <= 0 || radius > 180 {
		log.Error("Invalid radius detected using default", "input", radius, "default", 0.01)
		radius = defaultSearchRadius
	} else if radius != defaultSearchRadius {
		log.Info("Using custom search radius", "radius", radius)
	}

	pointsPerThread := cmd.Int("points-per-thread")
	if pointsPerThread <= 0 {
		pointsPerThread = 1000
	}

	cacheFile := cmd.String("points")

	// Detect cache format to decide loading path
	isV2 := detectV2Cache(cacheFile)

	var rgeo geocoder.Geocoder
	var closer io.Closer

	if isV2 {
		log.Info("Detected v2 cache, loading via mmap")
		rgeoDisk, err := geocoder.LoadGeoCoderFromFileDisk(cacheFile,
			geocoder.WithLogger(log), geocoder.WithSearchRadius(radius))
		if err != nil {
			return err
		}
		rgeo = rgeoDisk
		closer = rgeoDisk
	} else {
		rgeoMem, err := geocoder.LoadGeoCoderFromFile(cacheFile,
			geocoder.WithLogger(log), geocoder.WithSearchRadius(radius))
		if err != nil {
			return err
		}
		rgeo = rgeoMem
	}

	if closer != nil {
		defer closer.Close()
	}

	var fgeo *fgeocode.Geocoder
	if cmd.Bool("fgeocode") {
		source, ok := rgeo.(fgeocode.Source)
		if !ok {
			log.Warn("geocoder does not support forward indexing")
		} else {
			fgeo = fgeocode.New(fgeocode.Config{
				Source:    source,
				IndexDir:  cmd.String("fgeocode-index"),
				CacheFile: cacheFile,
				Logger:    log,
			})
			defer fgeo.Close()
		}
	}

	runtime.GC()

	return server.Run(ctx, cmd.String("listen"), rgeo, fgeo, pointsPerThread, log)
}

// detectV2Cache reads the first 8 bytes of a cache file and returns true
// if it's a v2 format cache (magic "RGEO" + compat level 2).
func detectV2Cache(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()

	var magic [4]byte
	if _, err := f.Read(magic[:]); err != nil {
		return false
	}
	if string(magic[:]) != "RGEO" {
		return false
	}

	var compatBuf [4]byte
	if _, err := f.Read(compatBuf[:]); err != nil {
		return false
	}

	return binary.LittleEndian.Uint32(compatBuf[:]) == savev2.COMPATIBILITY_LEVEL
}

func tuneGC() error {
	_, err := memlimit.Set(
		memlimit.WithRatio(0.85),
		memlimit.WithProvider(
			memlimit.ApplyFallback(
				memlimit.FromCgroup,
				memlimit.FromSystem,
			),
		),
		memlimit.WithLogger(slog.Default()),
	)
	if err != nil {
		return fmt.Errorf("error setting memory limit: %s", err.Error())
	}

	// Generation is memory-bound, not allocation-throughput-bound. Keep normal
	// collection pacing and a soft limit below the host RAM: with GOGC=off the
	// heap grew to tens of gigabytes and the process was OOM-killed on CI.
	debug.SetGCPercent(100)
	return nil
}

// Free-space thresholds, as multiples of the total input size. Measured on a
// 4-input extract: the spool and sort runs come to roughly 2x the input and the
// v2 output to 1.6x, so 4x covers a run on one filesystem with some margin;
// below 2x it cannot complete.
const (
	diskWarnFactor = 4
	diskFailFactor = 2
)

func checkDiskSpace(log *slog.Logger, inputs []string, spoolDir, outputPath string) error {
	var total uint64
	for _, in := range inputs {
		st, err := os.Stat(in)
		if err != nil {
			return err
		}
		total += uint64(st.Size())
	}
	for _, dir := range []string{spoolDir, filepath.Dir(outputPath)} {
		free, ok := diskcheck.Free(dir)
		if !ok {
			continue
		}
		switch {
		case free < total*diskFailFactor:
			return fmt.Errorf(
				"not enough free disk space on %s: %d MiB free, need at least %d MiB (%dx the %d MiB input); use --skip-disk-check to override",
				dir, free>>20, (total*diskFailFactor)>>20, diskFailFactor, total>>20,
			)
		case free < total*diskWarnFactor:
			log.Warn("Free disk space may be too low for generation",
				"dir", dir, "free_mib", free>>20, "input_mib", total>>20)
		}
	}
	return nil
}
