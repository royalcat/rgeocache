package test

import (
	"io"
	"iter"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/paulmach/osm"
	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/osmrepo/pbf"
	"golang.org/x/exp/mmap"
)

const benchLocale = "ru"

// BenchmarkRepositoryLondon measures the repository-level methods against the
// London extract through osmpbfdb. It is intentionally limited to the London
// PBF; the remote sources need live endpoints and are not benchmarked.
func BenchmarkRepositoryLondon(b *testing.B) {
	slog.SetDefault(slog.New(slog.DiscardHandler))

	if err := DownloadTestOSMFile(LondonFileURL, LondonFileName); err != nil {
		b.Fatalf("download London PBF: %v", err)
	}
	file, err := mmap.Open(LondonFileName)
	if err != nil {
		b.Fatalf("open London PBF: %v", err)
	}
	b.Cleanup(func() { _ = file.Close() })

	// Build the osmpbfdb index once. Each sub-benchmark opens a fresh database
	// so block and coordinate caches do not leak between methods.
	indexDir := filepath.Join(b.TempDir(), "osm-index")
	setupDB := openBenchDB(b, file, indexDir)
	defer func() { _ = setupDB.Close() }()

	nodeBatches := collectNodeBatches(b, setupDB)

	b.ResetTimer()

	b.Run("IterAddressPoints", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		for b.Loop() {
			repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
			consume(b, repo.IterAddressPoints())
		}
	})

	b.Run("IterWayFeatures", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		for b.Loop() {
			repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
			consume(b, repo.IterWayFeatures())
		}
	})

	b.Run("IterRelationFeatures", func(b *testing.B) {
		b.Run("cold", func(b *testing.B) {
			db := openBenchDB(b, file, indexDir)
			defer func() { _ = db.Close() }()

			for b.Loop() {
				repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
				consume(b, repo.IterRelationFeatures())
			}
		})

		b.Run("after-way-features", func(b *testing.B) {
			db := openBenchDB(b, file, indexDir)
			defer func() { _ = db.Close() }()

			for b.Loop() {
				b.StopTimer()
				repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
				consume(b, repo.IterWayFeatures())
				b.StartTimer()

				consume(b, repo.IterRelationFeatures())
			}
		})
	})

	b.Run("IterZones", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		for b.Loop() {
			repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
			consume(b, repo.IterZones())
		}
	})

	b.Run("IterTranslations", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		for b.Loop() {
			repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
			consume(b, repo.IterTranslations())
		}
	})

	b.Run("NodeCoords", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		resolver := osmrepo.NodeResolver(pbf.New(db, pbf.WithLocale(benchLocale)))
		dst := make([][]osmrepo.RoadNode, len(nodeBatches))
		for i, batch := range nodeBatches {
			dst[i] = make([]osmrepo.RoadNode, len(batch))
		}

		b.ResetTimer()
		for b.Loop() {
			for i, batch := range nodeBatches {
				if err := resolver.NodeCoords(batch, dst[i]); err != nil {
					b.Fatalf("NodeCoords: %v", err)
				}
			}
		}
	})

	b.Run("Counts", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
		b.ResetTimer()
		for b.Loop() {
			_ = repo.Counts()
		}
	})

	b.Run("PlanTiles", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
		opts := osmrepo.TileOptions{MaxElements: 1 << 40}
		b.ResetTimer()
		for b.Loop() {
			if _, err := repo.PlanTiles(opts); err != nil {
				b.Fatalf("PlanTiles: %v", err)
			}
		}
	})

	b.Run("GeneratorOrder", func(b *testing.B) {
		db := openBenchDB(b, file, indexDir)
		defer func() { _ = db.Close() }()

		for b.Loop() {
			repo := osmrepo.Repository(pbf.New(db, pbf.WithLocale(benchLocale)))
			consume(b, repo.IterTranslations())
			consume(b, repo.IterZones())
			consume(b, repo.IterWayFeatures())
			consume(b, repo.IterRelationFeatures())
		}
	})
}

func openBenchDB(b *testing.B, r io.ReaderAt, indexDir string) *osmpbfdb.DB {
	b.Helper()
	db, err := osmpbfdb.OpenDB(r, osmpbfdb.Config{
		IndexDir:  indexDir,
		CacheType: osmpbfdb.CacheTypeWeak,
		SkipInfo:  true,
	})
	if err != nil {
		b.Fatalf("open osmpbfdb: %v", err)
	}
	return db
}

// collectNodeBatches gathers a bounded, deterministic sample of unresolved
// road-node ids from the London ways. NodeCoords is called per way by the
// generator; the benchmark uses fixed 128-id batches over the sample.
func collectNodeBatches(b *testing.B, db *osmpbfdb.DB) [][]osm.NodeID {
	b.Helper()

	const (
		maxNodeIDs = 4096
		batchSize  = 128
	)

	repo := pbf.New(db, pbf.WithLocale(benchLocale))
	var ids []osm.NodeID
	for feature, err := range repo.IterWayFeatures() {
		if err != nil {
			b.Fatalf("IterWayFeatures: %v", err)
		}
		if feature.Road == nil {
			continue
		}
		for _, node := range feature.Road.Nodes {
			if node.Found {
				continue
			}
			ids = append(ids, node.ID)
			if len(ids) >= maxNodeIDs {
				break
			}
		}
		if len(ids) >= maxNodeIDs {
			break
		}
	}
	if len(ids) == 0 {
		b.Fatal("no unresolved road nodes in the London extract")
	}

	batches := make([][]osm.NodeID, 0, (len(ids)+batchSize-1)/batchSize)
	for len(ids) > 0 {
		n := min(len(ids), batchSize)
		batches = append(batches, ids[:n:n])
		ids = ids[n:]
	}
	return batches
}

func consume[T any](b *testing.B, seq iter.Seq2[T, error]) {
	for _, err := range seq {
		if err != nil {
			b.Fatalf("repository stream: %v", err)
		}
	}
}
