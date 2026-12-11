package main

import (
	"io"
	"iter"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/osmrepo/overpass"
	"github.com/royalcat/rgeocache/internal/osmrepo/pbf"
	"github.com/royalcat/rgeocache/internal/osmrepo/postpass"
)

// fakeOsmDB is an empty osmpbfdb.OsmDB that counts Close calls.
type fakeOsmDB struct {
	closes int
}

func (d *fakeOsmDB) GetNode(osm.NodeID) (*osm.Node, error) { return nil, osmrepo.ErrNotFound }
func (d *fakeOsmDB) GetWay(osm.WayID) (*osm.Way, error)    { return nil, osmrepo.ErrNotFound }
func (d *fakeOsmDB) GetRelation(osm.RelationID) (*osm.Relation, error) {
	return nil, osmrepo.ErrNotFound
}
func (d *fakeOsmDB) GetObject(osm.FeatureID) (osm.Object, error) { return nil, osmrepo.ErrNotFound }

func (d *fakeOsmDB) IterNodes() iter.Seq2[*osm.Node, error] {
	return func(func(*osm.Node, error) bool) {}
}

func (d *fakeOsmDB) IterWays() iter.Seq2[*osm.Way, error] {
	return func(func(*osm.Way, error) bool) {}
}

func (d *fakeOsmDB) IterRelations() iter.Seq2[*osm.Relation, error] {
	return func(func(*osm.Relation, error) bool) {}
}

func (d *fakeOsmDB) CountNodes() int64     { return 0 }
func (d *fakeOsmDB) CountWays() int64      { return 0 }
func (d *fakeOsmDB) CountRelations() int64 { return 0 }

func (d *fakeOsmDB) Close() error {
	d.closes++
	return nil
}

// closeCounter counts Close calls on a mapped file.
type closeCounter struct {
	closes int
}

func (c *closeCounter) Close() error {
	c.closes++
	return nil
}

// TestOpenSourceRepositoryPostpass checks that the CLI builds the native
// domain Postpass source directly, without any adapter.
func TestOpenSourceRepositoryPostpass(t *testing.T) {
	plan := sourcePlan{Postpass: &postpass.Config{
		URL:    "http://example.test/api",
		BBox:   orb.Bound{Min: orb.Point{-1, -1}, Max: orb.Point{1, 1}},
		Locale: "ru",
	}}

	repo, err := openSourceRepository(plan, nil, nil)
	if err != nil {
		t.Fatalf("openSourceRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	if _, ok := repo.(*postpass.Repository); !ok {
		t.Fatalf("repository is %T, want the native *postpass.Repository", repo)
	}
	if _, ok := repo.(osmrepo.NodeResolver); ok {
		t.Error("Postpass repository implements NodeResolver, want a coordinate-carrying source")
	}
}

// TestOpenSourceRepositoryOverpass checks that the CLI builds the native
// domain Overpass source directly, without any adapter.
func TestOpenSourceRepositoryOverpass(t *testing.T) {
	plan := sourcePlan{Overpass: &overpass.Config{
		URL:  "http://example.test/api",
		BBox: orb.Bound{Min: orb.Point{-1, -1}, Max: orb.Point{1, 1}},
	}}

	repo, err := openSourceRepository(plan, nil, nil)
	if err != nil {
		t.Fatalf("openSourceRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	if _, ok := repo.(*overpass.Repository); !ok {
		t.Fatalf("repository is %T, want the native *overpass.Repository", repo)
	}
	if _, ok := repo.(osmrepo.NodeResolver); ok {
		t.Error("Overpass repository implements NodeResolver, want a coordinate-carrying source")
	}
}

// TestMappedRepositoryIsDomainAndClosesOnce checks the PBF mapping wrapper: it
// implements the domain interface, and closing it closes the database and the
// mapped files exactly once.
func TestMappedRepositoryIsDomainAndClosesOnce(t *testing.T) {
	db := &fakeOsmDB{}
	files := &closeCounter{}
	repo := &mappedRepository{Repository: pbf.New(db), files: []io.Closer{files}}

	var source osmrepo.Repository = repo
	for _, err := range source.IterAddressPoints() {
		if err != nil {
			t.Fatalf("IterAddressPoints: %v", err)
		}
	}
	if _, ok := source.(osmrepo.NodeResolver); !ok {
		t.Error("mapped PBF repository does not implement NodeResolver")
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if db.closes != 1 {
		t.Fatalf("database closed %d times, want 1", db.closes)
	}
	if files.closes != 1 {
		t.Fatalf("mapped file closed %d times, want 1", files.closes)
	}
}
