package geoparser

import (
	"iter"
	"testing"
	"time"

	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// emptySource is an osmrepo.Repository with no objects.
type emptySource struct{}

func (emptySource) IterAddressPoints() iter.Seq2[osmrepo.AddressPoint, error] {
	return func(func(osmrepo.AddressPoint, error) bool) {}
}

func (emptySource) IterWayFeatures() iter.Seq2[osmrepo.WayFeature, error] {
	return func(func(osmrepo.WayFeature, error) bool) {}
}

func (emptySource) IterRelationFeatures() iter.Seq2[osmrepo.RelationFeature, error] {
	return func(func(osmrepo.RelationFeature, error) bool) {}
}

func (emptySource) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(func(osmrepo.Zone, error) bool) {}
}

func (emptySource) IterTranslations() iter.Seq2[osmrepo.NameTranslation, error] {
	return func(func(osmrepo.NameTranslation, error) bool) {}
}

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
		got := cacheDateCreated(configured, datedSource{date: sourceDate})
		if !got.Equal(configured) {
			t.Fatalf("date = %v, want %v", got, configured)
		}
	})

	t.Run("source date", func(t *testing.T) {
		got := cacheDateCreated(time.Time{}, datedSource{date: sourceDate})
		if !got.Equal(sourceDate) {
			t.Fatalf("date = %v, want %v", got, sourceDate)
		}
	})

	t.Run("zero source date falls back to now", func(t *testing.T) {
		before := time.Now()
		got := cacheDateCreated(time.Time{}, datedSource{})
		after := time.Now()
		if got.Before(before) || got.After(after) {
			t.Fatalf("date = %v, want between %v and %v", got, before, after)
		}
	})

	t.Run("empty repository metadata falls back to now", func(t *testing.T) {
		before := time.Now()
		got := cacheDateCreated(time.Time{}, emptySource{})
		after := time.Now()
		if got.Before(before) || got.After(after) {
			t.Fatalf("date = %v, want between %v and %v", got, before, after)
		}
	})
}
