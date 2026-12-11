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

// relationDB is a countDB that serves a fixed relation list.
type relationDB struct {
	countDB
	relations []*osm.Relation
	iterCalls int
}

func (d *relationDB) IterRelations() iter.Seq2[*osm.Relation, error] {
	return func(yield func(*osm.Relation, error) bool) {
		d.iterCalls++
		for _, rel := range d.relations {
			if !yield(rel, nil) {
				return
			}
		}
	}
}

func relation(id osm.RelationID, kv ...string) *osm.Relation {
	tags := make(osm.Tags, 0, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		tags = append(tags, osm.Tag{Key: kv[i], Value: kv[i+1]})
	}
	return &osm.Relation{ID: id, Tags: tags}
}

func TestIterTranslations(t *testing.T) {
	db := &relationDB{relations: []*osm.Relation{
		relation(1, "type", "associatedStreet", "name", "Main Street", "name:ru", "Главная улица"),
		relation(2, "type", "multipolygon", "landuse", "quarry", "name", "Quarry", "name:ru", "Карьер"),
		relation(3, "type", "route", "name", "Route 1", "name:ru", "Маршрут 1"),
		relation(4, "type", "associatedStreet", "name", "No Translation"),
		relation(5, "type", "route", "name", "Same", "name:ru", "Same"),
	}}

	repo := New(db, WithLocale("ru"))
	var got []osmrepo.NameTranslation
	for translation, err := range repo.IterTranslations() {
		if err != nil {
			t.Fatalf("IterTranslations: %v", err)
		}
		got = append(got, translation)
	}

	want := []osmrepo.NameTranslation{
		{Official: "Main Street", Localized: "Главная улица"},
		{Official: "Route 1", Localized: "Маршрут 1"},
	}
	if len(got) != len(want) {
		t.Fatalf("translations = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("translation %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestIterTranslationsWithoutLocale(t *testing.T) {
	db := &relationDB{relations: []*osm.Relation{
		relation(1, "type", "associatedStreet", "name", "Main Street", "name:ru", "Главная улица"),
	}}
	repo := New(db)

	count := 0
	for _, err := range repo.IterTranslations() {
		if err != nil {
			t.Fatalf("IterTranslations: %v", err)
		}
		count++
	}
	if count != 0 {
		t.Errorf("got %d translations with an empty locale, want none", count)
	}
	if db.iterCalls != 0 {
		t.Errorf("database scan ran %d times with an empty locale, want 0", db.iterCalls)
	}
}

func TestIterRelationsSkipsTranslations(t *testing.T) {
	db := &relationDB{relations: []*osm.Relation{
		relation(1, "type", "associatedStreet", "name", "Main Street", "name:ru", "Главная улица"),
		relation(2, "type", "route", "name", "Route 1", "name:ru", "Маршрут 1"),
		relation(3, "type", "multipolygon", "landuse", "quarry", "name", "Quarry"),
	}}
	repo := New(db, WithLocale("ru"))

	var ids []osm.RelationID
	for rel, err := range repo.IterRelations() {
		if err != nil {
			t.Fatalf("IterRelations: %v", err)
		}
		if rel.Kinds == 0 {
			t.Errorf("relation %d has no kinds", rel.Object.ID)
		}
		ids = append(ids, rel.Object.ID)
	}
	if len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("relation ids = %v, want only the geometry relation 3", ids)
	}
}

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

// zoneDB is a relationDB that also serves relation member ways.
type zoneDB struct {
	relationDB
	ways map[osm.WayID]*osm.Way
}

func (d *zoneDB) GetWay(id osm.WayID) (*osm.Way, error) {
	way, ok := d.ways[id]
	if !ok {
		return nil, osmrepo.ErrNotFound
	}
	return way, nil
}

func TestIterZonesNames(t *testing.T) {
	db := &zoneDB{
		relationDB: relationDB{relations: []*osm.Relation{
			relation(1,
				"type", "boundary",
				"boundary", "administrative",
				"admin_level", "4",
				"name", "Region",
				"name:ru", "Регион",
				"name:en", "Region EN",
			),
		}},
		ways: map[osm.WayID]*osm.Way{
			10: {ID: 10, Nodes: osm.WayNodes{
				{ID: 1, Lon: 10, Lat: 10},
				{ID: 2, Lon: 11, Lat: 10},
				{ID: 3, Lon: 11, Lat: 11},
				{ID: 1, Lon: 10, Lat: 10},
			}},
		},
	}
	db.relations[0].Members = osm.Members{{Type: osm.TypeWay, Ref: 10, Role: "outer"}}

	repo := New(db, WithLocale("ru"))

	zones := 0
	for zone, err := range repo.IterZones() {
		if err != nil {
			t.Fatalf("IterZones: %v", err)
		}
		zones++
		if zone.ID != 1 || zone.Kind != osmrepo.ZoneRegion {
			t.Errorf("zone = %+v, want region 1", zone)
		}
		want := osmrepo.LocalizedNames{Official: "Region", Localized: "Регион"}
		if zone.Names != want {
			t.Errorf("names = %+v, want %+v", zone.Names, want)
		}
		if len(zone.Polygon) != 1 {
			t.Errorf("polygon = %v, want one polygon", zone.Polygon)
		}
	}
	if zones != 1 {
		t.Fatalf("got %d zones, want 1", zones)
	}
}
