package geoparser

import (
	"iter"
	"testing"
	"time"

	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// emptySource is an osmrepo.Source with no objects.
type emptySource struct{}

func (emptySource) IterNodes() iter.Seq2[*osm.Node, error] {
	return func(yield func(*osm.Node, error) bool) {}
}

func (emptySource) IterWays() iter.Seq2[*osm.Way, error] {
	return func(yield func(*osm.Way, error) bool) {}
}

func (emptySource) IterRelations() iter.Seq2[*osm.Relation, error] {
	return func(yield func(*osm.Relation, error) bool) {}
}

func (emptySource) CountNodes() int64     { return 0 }
func (emptySource) CountWays() int64      { return 0 }
func (emptySource) CountRelations() int64 { return 0 }
func (emptySource) Close() error          { return nil }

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

	t.Run("source without metadata falls back to now", func(t *testing.T) {
		before := time.Now()
		got := cacheDateCreated(time.Time{}, emptySource{})
		after := time.Now()
		if got.Before(before) || got.After(after) {
			t.Fatalf("date = %v, want between %v and %v", got, before, after)
		}
	})
}
