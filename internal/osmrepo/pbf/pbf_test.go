package pbf

import (
	"iter"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// countDB is an osmpbfdb.OsmDB with only the object counts populated.
type countDB struct {
	nodes     int64
	ways      int64
	relations int64
}

func (d *countDB) GetNode(osm.NodeID) (*osm.Node, error)             { return nil, nil }
func (d *countDB) GetWay(osm.WayID) (*osm.Way, error)                { return nil, nil }
func (d *countDB) GetRelation(osm.RelationID) (*osm.Relation, error) { return nil, nil }
func (d *countDB) GetObject(osm.FeatureID) (osm.Object, error)       { return nil, nil }

func (d *countDB) IterNodes() iter.Seq2[*osm.Node, error] {
	return func(func(*osm.Node, error) bool) {}
}

func (d *countDB) IterWays() iter.Seq2[*osm.Way, error] {
	return func(func(*osm.Way, error) bool) {}
}

func (d *countDB) IterRelations() iter.Seq2[*osm.Relation, error] {
	return func(func(*osm.Relation, error) bool) {}
}

func (d *countDB) CountNodes() int64     { return d.nodes }
func (d *countDB) CountWays() int64      { return d.ways }
func (d *countDB) CountRelations() int64 { return d.relations }
func (d *countDB) Close() error          { return nil }

func TestPlanTilesReturnsWorldTile(t *testing.T) {
	repo := New(&countDB{nodes: 5, ways: 6, relations: 7})

	tiles, err := repo.PlanTiles(osmrepo.TileOptions{MaxElements: 1})
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	if len(tiles) != 1 {
		t.Fatalf("got %d tiles, want the whole repository as one tile", len(tiles))
	}

	wantBBox := orb.Bound{Min: orb.Point{-180, -90}, Max: orb.Point{180, 90}}
	if tiles[0].BBox != wantBBox {
		t.Errorf("bbox = %v, want %v", tiles[0].BBox, wantBBox)
	}

	// PBF counts are object-type overestimates of the classified streams.
	wantCounts := osmrepo.Counts{
		AddressNodes:         5,
		RoadWays:             6,
		BuildingWays:         6,
		ZoneRelations:        7,
		BuildingRelations:    7,
		AreaRelations:        7,
		TranslationRelations: 7,
	}
	if tiles[0].Counts != wantCounts {
		t.Errorf("counts = %+v, want %+v", tiles[0].Counts, wantCounts)
	}
}

func TestPlanTilesValidatesOptions(t *testing.T) {
	repo := New(&countDB{})
	if _, err := repo.PlanTiles(osmrepo.TileOptions{}); err == nil {
		t.Fatal("PlanTiles without MaxElements succeeded, want an error")
	}
}
