package geoparser

import (
	"iter"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// emptySource is an osmrepo.RawRepository with no objects.
type emptySource struct{}

func (emptySource) IterAddressNodes() iter.Seq2[*osm.Node, error] {
	return func(yield func(*osm.Node, error) bool) {}
}

func (emptySource) IterWays() iter.Seq2[osmrepo.Way, error] {
	return func(yield func(osmrepo.Way, error) bool) {}
}

func (emptySource) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	return func(yield func(osmrepo.Relation, error) bool) {}
}

func (emptySource) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(yield func(osmrepo.Zone, error) bool) {}
}

func (emptySource) IterTranslations() iter.Seq2[osmrepo.NameTranslation, error] {
	return func(yield func(osmrepo.NameTranslation, error) bool) {}
}

func (emptySource) RelationPolygon(*osm.Relation) (orb.MultiPolygon, error) {
	return nil, osmrepo.ErrNotFound
}

func (emptySource) NodeCoords(ids []osm.NodeID, dst []osmrepo.NodeCoord) error { return nil }

func (emptySource) Counts() osmrepo.Counts { return osmrepo.Counts{} }
func (emptySource) PlanTiles(osmrepo.TileOptions) ([]osmrepo.Tile, error) {
	return nil, nil
}
func (emptySource) Metadata() osmrepo.Metadata     { return osmrepo.Metadata{} }
func (emptySource) Stats() osmrepo.CoordCacheStats { return osmrepo.CoordCacheStats{} }
func (emptySource) Close() error                   { return nil }

// datedSource is an emptySource that also reports metadata.
type datedSource struct {
	emptySource
	date time.Time
}

func (s datedSource) Metadata() osmrepo.Metadata {
	return osmrepo.Metadata{DateCreated: s.date, Source: "test"}
}

func TestCacheDateCreated(t *testing.T) {
	configured := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sourceDate := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)

	t.Run("configured wins", func(t *testing.T) {
		got := cacheDateCreated(configured, osmrepo.NewProjector(datedSource{date: sourceDate}, ""))
		if !got.Equal(configured) {
			t.Fatalf("date = %v, want %v", got, configured)
		}
	})

	t.Run("source date", func(t *testing.T) {
		got := cacheDateCreated(time.Time{}, osmrepo.NewProjector(datedSource{date: sourceDate}, ""))
		if !got.Equal(sourceDate) {
			t.Fatalf("date = %v, want %v", got, sourceDate)
		}
	})

	t.Run("zero source date falls back to now", func(t *testing.T) {
		before := time.Now()
		got := cacheDateCreated(time.Time{}, osmrepo.NewProjector(datedSource{}, ""))
		after := time.Now()
		if got.Before(before) || got.After(after) {
			t.Fatalf("date = %v, want between %v and %v", got, before, after)
		}
	})

	t.Run("empty repository metadata falls back to now", func(t *testing.T) {
		before := time.Now()
		got := cacheDateCreated(time.Time{}, osmrepo.NewProjector(emptySource{}, ""))
		after := time.Now()
		if got.Before(before) || got.After(after) {
			t.Fatalf("date = %v, want between %v and %v", got, before, after)
		}
	})
}
