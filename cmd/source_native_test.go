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

// rawOnly is an osmrepo.RawRepository with no objects, standing in for a
// source that only implements the raw interface and still needs the adapter.
type rawOnly struct {
	closes int
}

func (*rawOnly) IterAddressNodes() iter.Seq2[*osm.Node, error] {
	return func(func(*osm.Node, error) bool) {}
}

func (*rawOnly) IterWays() iter.Seq2[osmrepo.Way, error] {
	return func(func(osmrepo.Way, error) bool) {}
}

func (*rawOnly) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	return func(func(osmrepo.Relation, error) bool) {}
}

func (*rawOnly) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(func(osmrepo.Zone, error) bool) {}
}

func (*rawOnly) IterTranslations() iter.Seq2[osmrepo.NameTranslation, error] {
	return func(func(osmrepo.NameTranslation, error) bool) {}
}

func (*rawOnly) RelationPolygon(*osm.Relation) (orb.MultiPolygon, error) {
	return nil, osmrepo.ErrNotFound
}

func (*rawOnly) NodeCoords([]osm.NodeID, []osmrepo.NodeCoord) error { return nil }

func (*rawOnly) Counts() osmrepo.Counts                                { return osmrepo.Counts{} }
func (*rawOnly) PlanTiles(osmrepo.TileOptions) ([]osmrepo.Tile, error) { return nil, nil }
func (*rawOnly) Metadata() osmrepo.Metadata                            { return osmrepo.Metadata{} }
func (*rawOnly) Stats() osmrepo.CoordCacheStats                        { return osmrepo.CoordCacheStats{} }

func (r *rawOnly) Close() error {
	r.closes++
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

var _ osmrepo.RawRepository = (*rawOnly)(nil)

// TestProjectedRepositoryUsesNativePBF checks that a PBF source is used as its
// own projected repository: no adapter and therefore no second projection pass.
func TestProjectedRepositoryUsesNativePBF(t *testing.T) {
	raw := pbf.New(&fakeOsmDB{}, pbf.WithLocale("ru"))
	repo := projectedRepository(raw, "ru")

	native, ok := repo.(*pbf.Repository)
	if !ok {
		t.Fatalf("projected repository is %T, want the native *pbf.Repository", repo)
	}
	if native != raw {
		t.Fatal("projected repository is a different PBF repository")
	}
}

// TestProjectedRepositoryUsesNativePostpass checks that Postpass is used as its
// own projected repository: generation does not go through the adapter.
func TestProjectedRepositoryUsesNativePostpass(t *testing.T) {
	raw, err := postpass.New(postpass.Config{
		URL:    "http://example.test/api",
		BBox:   orb.Bound{Min: orb.Point{-1, -1}, Max: orb.Point{1, 1}},
		Locale: "ru",
	})
	if err != nil {
		t.Fatalf("postpass.New: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	repo := projectedRepository(raw, "ru")
	native, ok := repo.(*postpass.Repository)
	if !ok {
		t.Fatalf("projected repository is %T, want the native *postpass.Repository", repo)
	}
	if native != raw {
		t.Fatal("projected repository is a different Postpass repository")
	}
}

// TestProjectedRepositoryUsesNativeOverpass checks that Overpass is used as its
// own projected repository: generation does not go through the adapter.
func TestProjectedRepositoryUsesNativeOverpass(t *testing.T) {
	raw, err := overpass.New(overpass.Config{
		URL:  "http://example.test/api",
		BBox: orb.Bound{Min: orb.Point{-1, -1}, Max: orb.Point{1, 1}},
	})
	if err != nil {
		t.Fatalf("overpass.New: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	repo := projectedRepository(raw, "ru")
	native, ok := repo.(*overpass.Repository)
	if !ok {
		t.Fatalf("projected repository is %T, want the native *overpass.Repository", repo)
	}
	if native != raw {
		t.Fatal("projected repository is a different Overpass repository")
	}
}

// TestProjectedRepositoryWrapsRawSource checks that a bare source which only
// implements the raw interface still gets the adapter.
func TestProjectedRepositoryWrapsRawSource(t *testing.T) {
	raw := &rawOnly{}
	repo := projectedRepository(raw, "ru")

	if _, ok := repo.(*osmrepo.Projector); !ok {
		t.Fatalf("projected repository is %T, want a *osmrepo.Projector", repo)
	}
	if err := repo.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if raw.closes != 1 {
		t.Fatalf("raw source closed %d times, want 1", raw.closes)
	}
}

// TestMappedRepositoryIsProjectedAndClosesOnce checks the PBF mapping wrapper:
// it exposes both interfaces, the projected selection keeps it as-is, and
// closing it closes the database and the mapped files exactly once.
func TestMappedRepositoryIsProjectedAndClosesOnce(t *testing.T) {
	db := &fakeOsmDB{}
	files := &closeCounter{}
	repo := &mappedRepository{Repository: pbf.New(db), files: []io.Closer{files}}

	var raw osmrepo.RawRepository = repo
	if got := projectedRepository(raw, ""); got != repo {
		t.Fatalf("projected repository is %T, want the mapped PBF repository", got)
	}

	for _, err := range repo.IterAddressPoints() {
		if err != nil {
			t.Fatalf("IterAddressPoints: %v", err)
		}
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
