package pbf

import (
	"io"
	"iter"
	"log/slog"
	"reflect"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/osmpbfdb"
	cachemodel "github.com/royalcat/rgeocache/cachesaver/model"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// domainDB is an osmpbfdb.OsmDB serving a fixed object set through its
// iterators and lookups. It counts how many times each stream is opened, so a
// projection that scans a source stream twice is visible.
type domainDB struct {
	nodes     []*osm.Node
	ways      []*osm.Way
	relations []*osm.Relation
	waysByID  map[osm.WayID]*osm.Way

	nodeCalls     int
	wayCalls      int
	relationCalls int
	wayGetCalls   int
}

func (d *domainDB) GetNode(id osm.NodeID) (*osm.Node, error) {
	for _, node := range d.nodes {
		if node != nil && node.ID == id {
			return node, nil
		}
	}
	return nil, osmpbfdb.ErrNotFound
}

func (d *domainDB) GetWay(id osm.WayID) (*osm.Way, error) {
	d.wayGetCalls++
	way, ok := d.waysByID[id]
	if !ok {
		return nil, osmrepo.ErrNotFound
	}
	return way, nil
}

func (d *domainDB) GetRelation(id osm.RelationID) (*osm.Relation, error) {
	for _, rel := range d.relations {
		if rel != nil && rel.ID == id {
			return rel, nil
		}
	}
	return nil, osmrepo.ErrNotFound
}

func (d *domainDB) GetObject(id osm.FeatureID) (osm.Object, error) {
	switch id.Type() {
	case osm.TypeNode:
		return d.GetNode(id.NodeID())
	case osm.TypeWay:
		return d.GetWay(id.WayID())
	case osm.TypeRelation:
		return d.GetRelation(id.RelationID())
	}
	return nil, osmrepo.ErrNotFound
}

func (d *domainDB) IterNodes() iter.Seq2[*osm.Node, error] {
	d.nodeCalls++
	return func(yield func(*osm.Node, error) bool) {
		for _, node := range d.nodes {
			if !yield(node, nil) {
				return
			}
		}
	}
}

func (d *domainDB) IterWays() iter.Seq2[*osm.Way, error] {
	d.wayCalls++
	return func(yield func(*osm.Way, error) bool) {
		for _, way := range d.ways {
			if !yield(way, nil) {
				return
			}
		}
	}
}

func (d *domainDB) IterRelations() iter.Seq2[*osm.Relation, error] {
	d.relationCalls++
	return func(yield func(*osm.Relation, error) bool) {
		for _, rel := range d.relations {
			if !yield(rel, nil) {
				return
			}
		}
	}
}

func (d *domainDB) CountNodes() int64     { return int64(len(d.nodes)) }
func (d *domainDB) CountWays() int64      { return int64(len(d.ways)) }
func (d *domainDB) CountRelations() int64 { return int64(len(d.relations)) }
func (d *domainDB) Close() error          { return nil }

func tags(kv ...string) osm.Tags {
	out := make(osm.Tags, 0, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		out = append(out, osm.Tag{Key: kv[i], Value: kv[i+1]})
	}
	return out
}

// closedRing is a closed square way carrying its own node coordinates.
func closedRing(id osm.WayID, minLon, minLat, maxLon, maxLat float64) *osm.Way {
	return &osm.Way{ID: id, Nodes: osm.WayNodes{
		{ID: osm.NodeID(id*10 + 1), Lon: minLon, Lat: minLat},
		{ID: osm.NodeID(id*10 + 2), Lon: maxLon, Lat: minLat},
		{ID: osm.NodeID(id*10 + 3), Lon: maxLon, Lat: maxLat},
		{ID: osm.NodeID(id*10 + 4), Lon: minLon, Lat: maxLat},
		{ID: osm.NodeID(id*10 + 1), Lon: minLon, Lat: minLat},
	}}
}

// newDomainDB builds the fixture: localized address nodes, a road with a
// partially resolved node ring, a way building, every relation kind and the
// objects the classifier must drop.
func newDomainDB() *domainDB {
	outer := closedRing(100, 10, 10, 11, 11)
	inner := closedRing(101, 10.2, 10.2, 10.8, 10.8)
	db := &domainDB{
		nodes: []*osm.Node{
			{
				ID: 1, Lon: 10, Lat: 20,
				Tags: tags(
					"building", "yes",
					"addr:housenumber", "12",
					"addr:street", "Main Street",
					"addr:street:ru", "Главная улица",
					"addr:city", "Town",
					"addr:city:ru", "Город",
					"name", "House",
					"name:ru", "Дом",
				),
			},
			{
				ID: 2, Lon: 30, Lat: 40,
				Tags: tags("building", "yes", "addr:housenumber", "9"),
			},
			nil,
		},
		ways: []*osm.Way{
			outer,
			inner,
			{
				ID: 10,
				Tags: tags(
					"highway", "primary",
					"ref", "A1",
					"name", "Main Road",
					"name:ru", "Главная дорога",
					"addr:street", "Central Street",
					"addr:street:ru", "Центральная улица",
					"addr:city", "Town",
					"addr:city:ru", "Город",
					"oneway", "yes",
				),
				Nodes: osm.WayNodes{
					{ID: 1, Lon: 10, Lat: 20},
					{ID: 2},
				},
			},
			{
				ID: 11,
				Tags: tags(
					"building", "yes",
					"addr:housenumber", "7",
					"addr:street", "Main Street",
					"addr:street:ru", "Главная улица",
					"name", "Building",
					"name:ru", "Здание",
				),
				Nodes: osm.WayNodes{{ID: 3}, {ID: 4}},
			},
			{
				ID:    12,
				Tags:  tags("highway", "service"),
				Nodes: osm.WayNodes{{ID: 5}, {ID: 6}},
			},
		},
		relations: []*osm.Relation{
			{
				ID: 20,
				Tags: tags(
					"type", "multipolygon",
					"building", "yes",
					"addr:housenumber", "1",
					"addr:street", "Main Street",
					"addr:street:ru", "Главная улица",
					"name", "Mixed",
					"name:ru", "Смешанный",
					"addr:city", "Town",
				),
				Members: osm.Members{
					{Type: osm.TypeWay, Ref: 100, Role: "outer"},
					{Type: osm.TypeWay, Ref: 101, Role: "inner"},
				},
			},
			{
				ID: 21,
				Tags: tags(
					"type", "boundary",
					"landuse", "industrial",
					"name", "Factory",
					"addr:city", "Town",
				),
				Members: osm.Members{{Type: osm.TypeWay, Ref: 100, Role: "outer"}},
			},
			{
				ID: 22,
				Tags: tags(
					"type", "boundary",
					"boundary", "protected_area",
					"name", "Reserve",
				),
				Members: osm.Members{{Type: osm.TypeWay, Ref: 404, Role: "outer"}},
			},
			{
				ID: 23,
				Tags: tags(
					"type", "multipolygon",
					"landuse", "quarry",
					"building", "yes",
					"addr:housenumber", "2",
					"addr:street", "Quarry Road",
					"name", "Quarry",
				),
				Members: osm.Members{{Type: osm.TypeWay, Ref: 100, Role: "outer"}},
			},
			{
				ID: 24,
				Tags: tags(
					"type", "boundary",
					"building", "yes",
					"addr:housenumber", "3",
					"addr:street", "Boundary Street",
					"name", "Boundary Building",
				),
			},
			{
				ID: 25,
				Tags: tags(
					"type", "boundary",
					"admin_level", "4",
					"name", "Region",
					"name:ru", "Регион",
				),
				Members: osm.Members{{Type: osm.TypeWay, Ref: 100, Role: "outer"}},
			},
			{
				ID:   26,
				Tags: tags("type", "route", "name", "Route", "name:ru", "Маршрут"),
			},
			nil,
		},
		waysByID: map[osm.WayID]*osm.Way{100: outer, 101: inner},
	}
	return db
}

func collect[T any](t *testing.T, seq iter.Seq2[T, error]) []T {
	t.Helper()
	var out []T
	for item, err := range seq {
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		out = append(out, item)
	}
	return out
}

// TestNativeDomainStreams pins the native PBF projection against explicit
// golden records: address points, way features and relation roles.
func TestNativeDomainStreams(t *testing.T) {
	repo := New(newDomainDB(), WithLocale("ru"))

	t.Run("address points", func(t *testing.T) {
		got := collect(t, repo.IterAddressPoints())
		want := []osmrepo.AddressPoint{{
			Lon: 10, Lat: 20,
			Name:        osmrepo.LocalizedNames{Official: "House", Localized: "Дом"},
			Street:      osmrepo.LocalizedNames{Official: "Main Street", Localized: "Главная улица"},
			HouseNumber: "12",
			City:        osmrepo.LocalizedNames{Official: "Town", Localized: "Город"},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("address points = %+v, want %+v", got, want)
		}
	})

	t.Run("way features", func(t *testing.T) {
		got := collect(t, repo.IterWayFeatures())
		if len(got) != 2 {
			t.Fatalf("way features = %d, want the road and the building", len(got))
		}

		road := got[0]
		if road.ID != 10 || road.Road == nil || road.Building != nil {
			t.Fatalf("first feature = %+v, want road 10", road)
		}
		if road.Road.Ref != "A1" ||
			road.Road.Class != cachemodel.GraphClassPrimary ||
			road.Road.Oneway != cachemodel.GraphOnewayForward {
			t.Errorf("road = %+v, want ref A1, primary, forward", road.Road)
		}
		if road.Road.Name != (osmrepo.LocalizedNames{Official: "Main Road", Localized: "Главная дорога"}) ||
			road.Road.Street != (osmrepo.LocalizedNames{Official: "Central Street", Localized: "Центральная улица"}) ||
			road.Road.City != (osmrepo.LocalizedNames{Official: "Town", Localized: "Город"}) {
			t.Errorf("road names = %+v, want the localized tags", road.Road)
		}
		wantNodes := []osmrepo.RoadNode{
			{ID: 1, Lon: 10, Lat: 20, Found: true},
			{ID: 2},
		}
		if !reflect.DeepEqual(road.Road.Nodes, wantNodes) {
			t.Errorf("road nodes = %+v, want %+v", road.Road.Nodes, wantNodes)
		}

		building := got[1]
		if building.ID != 11 || building.Building == nil || building.Road != nil {
			t.Fatalf("second feature = %+v, want building 11", building)
		}
		if building.Building.HouseNumber != "7" ||
			building.Building.Name != (osmrepo.LocalizedNames{Official: "Building", Localized: "Здание"}) ||
			building.Building.Street != (osmrepo.LocalizedNames{Official: "Main Street", Localized: "Главная улица"}) {
			t.Errorf("building = %+v, want house 7 and localized names", building.Building)
		}
		wantBuildingNodes := []osmrepo.RoadNode{{ID: 3}, {ID: 4}}
		if !reflect.DeepEqual(building.Building.WayNodes, wantBuildingNodes) {
			t.Errorf("building nodes = %+v, want %+v", building.Building.WayNodes, wantBuildingNodes)
		}
	})

	t.Run("relation features", func(t *testing.T) {
		got := collect(t, repo.IterRelationFeatures())
		if len(got) != 6 {
			t.Fatalf("relation features = %d, want 6", len(got))
		}
		want := []struct {
			id       int64
			building bool
			area     bool
		}{
			{20, true, false},
			{21, false, true},
			{22, false, true},
			{23, true, true},
			{24, true, false},
			{25, false, false},
		}
		for i, exp := range want {
			feature := got[i]
			if feature.ID != exp.id ||
				(feature.Building != nil) != exp.building ||
				(feature.Area != nil) != exp.area {
				t.Errorf("feature %d = %+v, want relation %d building=%v area=%v",
					i, feature, exp.id, exp.building, exp.area)
			}
		}
	})

	t.Run("zones", func(t *testing.T) {
		got := collect(t, repo.IterZones())
		want := []osmrepo.Zone{{
			ID:      25,
			Kind:    osmrepo.ZoneRegion,
			Names:   osmrepo.LocalizedNames{Official: "Region", Localized: "Регион"},
			Polygon: orb.MultiPolygon{{{{10, 10}, {11, 10}, {11, 11}, {10, 11}, {10, 10}}}},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("zones = %+v, want %+v", got, want)
		}
	})
}

// TestNativeDomainScansRawStreamOnce guards the stream wrapping: one projected
// stream opens exactly the source stream it projects, never two.
func TestNativeDomainScansRawStreamOnce(t *testing.T) {
	t.Run("address points", func(t *testing.T) {
		db := newDomainDB()
		repo := New(db)
		collect(t, repo.IterAddressPoints())
		if db.nodeCalls != 1 || db.wayCalls != 0 || db.relationCalls != 0 {
			t.Fatalf("scans = nodes %d, ways %d, relations %d; want 1, 0, 0",
				db.nodeCalls, db.wayCalls, db.relationCalls)
		}
	})

	t.Run("way features", func(t *testing.T) {
		db := newDomainDB()
		repo := New(db)
		collect(t, repo.IterWayFeatures())
		if db.nodeCalls != 0 || db.wayCalls != 1 || db.relationCalls != 1 {
			t.Fatalf("scans = nodes %d, ways %d, relations %d; want 0, 1, 1 (the relation index)",
				db.nodeCalls, db.wayCalls, db.relationCalls)
		}
	})

	t.Run("relation features", func(t *testing.T) {
		db := newDomainDB()
		repo := New(db)
		collect(t, repo.IterRelationFeatures())
		if db.nodeCalls != 0 || db.wayCalls != 0 || db.relationCalls != 1 {
			t.Fatalf("scans = nodes %d, ways %d, relations %d; want 0, 0, 1",
				db.nodeCalls, db.wayCalls, db.relationCalls)
		}
	})
}

// TestRelationIndexScansOnce verifies that the translation, zone and relation
// feature streams share one classified relation index instead of scanning the
// database once per stream.
func TestRelationIndexScansOnce(t *testing.T) {
	db := newDomainDB()
	repo := New(db, WithLocale("ru"))

	collect(t, repo.IterTranslations())
	collect(t, repo.IterZones())
	collect(t, repo.IterRelationFeatures())

	if db.relationCalls != 1 {
		t.Fatalf("relation scans = %d, want 1", db.relationCalls)
	}
}

// TestWayCacheFeedsRelationPolygons verifies that member ways already read by
// IterWayFeatures are reused by relation polygon assembly. The only remaining
// lookup in the fixture is relation 22's missing member way 404.
func TestWayCacheFeedsRelationPolygons(t *testing.T) {
	db := newDomainDB()
	repo := New(db)

	collect(t, repo.IterWayFeatures())
	before := db.wayGetCalls
	collect(t, repo.IterRelationFeatures())

	if got := db.wayGetCalls - before; got != 1 {
		t.Fatalf("relation assembly GetWay calls = %d, want 1 (the missing member way)", got)
	}
}

// TestPolygonCacheReusesZonePolygon verifies that a relation that is both a
// zone and an addressable building is assembled once and reused by the
// relation-feature pass.
func TestPolygonCacheReusesZonePolygon(t *testing.T) {
	outer := closedRing(100, 10, 10, 11, 11)
	db := &domainDB{
		relations: []*osm.Relation{{
			ID: 1,
			Tags: tags(
				"type", "multipolygon",
				"admin_level", "4",
				"building", "yes",
				"addr:housenumber", "1",
				"addr:street", "Main Street",
				"name", "Both",
			),
			Members: osm.Members{{Type: osm.TypeWay, Ref: 100, Role: "outer"}},
		}},
		waysByID: map[osm.WayID]*osm.Way{100: outer},
	}
	repo := New(db)

	zones := collect(t, repo.IterZones())
	if len(zones) != 1 {
		t.Fatalf("zones = %d, want 1", len(zones))
	}
	if db.wayGetCalls != 1 {
		t.Fatalf("zone assembly GetWay calls = %d, want 1", db.wayGetCalls)
	}

	features := collect(t, repo.IterRelationFeatures())
	if len(features) != 1 || features[0].Building == nil || features[0].Building.Polygon == nil {
		t.Fatalf("relation features = %+v, want the building polygon", features)
	}
	if db.wayGetCalls != 1 {
		t.Fatalf("feature pass GetWay calls = %d, want the cached polygon", db.wayGetCalls)
	}
}

// TestNativeRelationFeaturePolygons pins the geometry rules the adapter also
// applies: multipolygon buildings and areas carry the assembled polygon, a
// boundary building carries none, and an unusable area keeps a nil polygon.
func TestNativeRelationFeaturePolygons(t *testing.T) {
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(logger)

	repo := New(newDomainDB(), WithLocale("ru"))
	features := collect(t, repo.IterRelationFeatures())
	if len(features) != 6 {
		t.Fatalf("relation features = %d, want 6", len(features))
	}

	multipolygon := features[0]
	if multipolygon.Building == nil || len(multipolygon.Building.Polygon) != 1 ||
		len(multipolygon.Building.Polygon[0]) != 2 {
		t.Fatalf("multipolygon building = %+v, want an outer ring and a hole", multipolygon.Building)
	}

	industrial := features[1]
	if industrial.Area == nil || len(industrial.Area.Polygon) != 1 {
		t.Fatalf("industrial area = %+v, want its assembled polygon", industrial.Area)
	}

	unusable := features[2]
	if unusable.Area == nil || unusable.Area.Polygon != nil {
		t.Fatalf("unusable area = %+v, want a nil polygon", unusable.Area)
	}

	mixed := features[3]
	if mixed.Building == nil || mixed.Area == nil ||
		mixed.Building.Polygon == nil || mixed.Area.Polygon == nil {
		t.Fatalf("mixed relation = %+v, want both roles with the shared polygon", mixed)
	}

	boundary := features[4]
	if boundary.Building == nil || boundary.Building.Polygon != nil {
		t.Fatalf("boundary building = %+v, want its address and no polygon", boundary.Building)
	}
}

// TestNativeRelationFeatureYieldSkipsZoneOnly checks that a zone-only relation
// is still yielded with both pointers nil, preserving the generator's seen and
// duplicate counters.
func TestNativeRelationFeatureYieldSkipsZoneOnly(t *testing.T) {
	repo := New(newDomainDB(), WithLocale("ru"))
	var zoneOnly []osmrepo.RelationFeature
	for feature, err := range repo.IterRelationFeatures() {
		if err != nil {
			t.Fatalf("IterRelationFeatures: %v", err)
		}
		if feature.Building == nil && feature.Area == nil {
			zoneOnly = append(zoneOnly, feature)
		}
	}
	if len(zoneOnly) != 1 || zoneOnly[0].ID != 25 {
		t.Fatalf("zone-only features = %+v, want relation 25", zoneOnly)
	}
}

// TestNodeCoords pins the optional NodeResolver implementation: resolved nodes
// carry their coordinates, a missing node reports Found == false without
// failing the batch.
func TestNodeCoords(t *testing.T) {
	repo := New(newDomainDB())
	ids := []osm.NodeID{1, 2, 99}
	dst := make([]osmrepo.RoadNode, len(ids))
	if err := repo.NodeCoords(ids, dst); err != nil {
		t.Fatalf("NodeCoords: %v", err)
	}
	want := []osmrepo.RoadNode{
		{ID: 1, Lon: 10, Lat: 20, Found: true},
		{ID: 2, Lon: 30, Lat: 40, Found: true},
		{ID: 99},
	}
	if !reflect.DeepEqual(dst, want) {
		t.Fatalf("NodeCoords = %+v, want %+v", dst, want)
	}
}
