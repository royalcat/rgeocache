package osmrepo

import (
	"iter"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// fakeRaw is a RawRepository fixture that records how many times each stream
// is opened.
type fakeRaw struct {
	addressCalls     int
	wayCalls         int
	relationCalls    int
	zoneCalls        int
	translationCalls int
	closeCalls       int

	nodes        []*osm.Node
	ways         []Way
	relations    []Relation
	polygons     map[int64]orb.MultiPolygon
	zones        []Zone
	translations []NameTranslation
	coords       map[osm.NodeID]NodeCoord
}

var _ RawRepository = (*fakeRaw)(nil)

func (r *fakeRaw) IterAddressNodes() iter.Seq2[*osm.Node, error] {
	r.addressCalls++
	return func(yield func(*osm.Node, error) bool) {
		for _, node := range r.nodes {
			if !yield(node, nil) {
				return
			}
		}
	}
}

func (r *fakeRaw) IterWays() iter.Seq2[Way, error] {
	r.wayCalls++
	return func(yield func(Way, error) bool) {
		for _, way := range r.ways {
			if !yield(way, nil) {
				return
			}
		}
	}
}

func (r *fakeRaw) IterRelations() iter.Seq2[Relation, error] {
	r.relationCalls++
	return func(yield func(Relation, error) bool) {
		for _, rel := range r.relations {
			if !yield(rel, nil) {
				return
			}
		}
	}
}

func (r *fakeRaw) IterZones() iter.Seq2[Zone, error] {
	r.zoneCalls++
	return func(yield func(Zone, error) bool) {
		for _, zone := range r.zones {
			if !yield(zone, nil) {
				return
			}
		}
	}
}

func (r *fakeRaw) IterTranslations() iter.Seq2[NameTranslation, error] {
	r.translationCalls++
	return func(yield func(NameTranslation, error) bool) {
		for _, translation := range r.translations {
			if !yield(translation, nil) {
				return
			}
		}
	}
}

func (r *fakeRaw) RelationPolygon(rel *osm.Relation) (orb.MultiPolygon, error) {
	if rel == nil {
		return nil, ErrNotFound
	}
	poly, ok := r.polygons[int64(rel.ID)]
	if !ok {
		return nil, ErrNotFound
	}
	return poly, nil
}

func (r *fakeRaw) NodeCoords(ids []osm.NodeID, dst []NodeCoord) error {
	for i, id := range ids {
		dst[i] = r.coords[id]
	}
	return nil
}

func (r *fakeRaw) Counts() Counts                        { return Counts{} }
func (r *fakeRaw) PlanTiles(TileOptions) ([]Tile, error) { return nil, nil }
func (r *fakeRaw) Metadata() Metadata                    { return Metadata{} }
func (r *fakeRaw) Stats() CoordCacheStats                { return CoordCacheStats{} }
func (r *fakeRaw) Close() error                          { r.closeCalls++; return nil }

func collectAddressPoints(t *testing.T, repo Repository) []AddressPoint {
	t.Helper()
	var points []AddressPoint
	for point, err := range repo.IterAddressPoints() {
		if err != nil {
			t.Fatalf("IterAddressPoints: %v", err)
		}
		points = append(points, point)
	}
	return points
}

func collectWayFeatures(t *testing.T, repo Repository) []WayFeature {
	t.Helper()
	var features []WayFeature
	for feature, err := range repo.IterWayFeatures() {
		if err != nil {
			t.Fatalf("IterWayFeatures: %v", err)
		}
		features = append(features, feature)
	}
	return features
}

func collectRelationFeatures(t *testing.T, repo Repository) []RelationFeature {
	t.Helper()
	var features []RelationFeature
	for feature, err := range repo.IterRelationFeatures() {
		if err != nil {
			t.Fatalf("IterRelationFeatures: %v", err)
		}
		features = append(features, feature)
	}
	return features
}

func TestProjectAddressPoints(t *testing.T) {
	raw := &fakeRaw{nodes: []*osm.Node{{
		ID:  1,
		Lon: 10,
		Lat: 20,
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
	}}}
	repo := NewProjector(raw, "ru")

	points := collectAddressPoints(t, repo)
	if len(points) != 1 {
		t.Fatalf("got %d address points, want 1", len(points))
	}
	got := points[0]
	if got.Lon != 10 || got.Lat != 20 {
		t.Errorf("coordinates = %v, %v; want 10, 20", got.Lon, got.Lat)
	}
	if got.HouseNumber != "12" {
		t.Errorf("house number = %q, want 12", got.HouseNumber)
	}
	if got.Name != (LocalizedNames{Official: "House", Localized: "Дом"}) {
		t.Errorf("name = %+v", got.Name)
	}
	if got.Street != (LocalizedNames{Official: "Main Street", Localized: "Главная улица"}) {
		t.Errorf("street = %+v", got.Street)
	}
	if got.City != (LocalizedNames{Official: "Town", Localized: "Город"}) {
		t.Errorf("city = %+v", got.City)
	}

	if raw.addressCalls != 1 {
		t.Errorf("address stream opened %d times, want 1", raw.addressCalls)
	}
	// No other stream may be scanned by an address projection.
	if raw.wayCalls != 0 || raw.relationCalls != 0 || raw.zoneCalls != 0 {
		t.Errorf("address projection scanned other streams: %+v", raw)
	}
}

func TestProjectWayFeatures(t *testing.T) {
	raw := &fakeRaw{
		ways: []Way{
			{
				Kind: WayRoad,
				Object: &osm.Way{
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
			},
			{
				Kind: WayBuilding,
				Object: &osm.Way{
					ID: 11,
					Tags: tags(
						"building", "yes",
						"addr:housenumber", "7",
						"addr:street", "Main Street",
						"addr:street:ru", "Главная улица",
						"name", "Building",
						"name:ru", "Здание",
						"addr:city", "Town",
					),
					Nodes: osm.WayNodes{
						{ID: 1, Lon: 10, Lat: 20},
						{ID: 3},
					},
				},
			},
		},
	}
	repo := NewProjector(raw, "ru")

	features := collectWayFeatures(t, repo)
	if len(features) != 2 {
		t.Fatalf("got %d way features, want 2", len(features))
	}

	road := features[0]
	if road.ID != 10 || road.Road == nil || road.Building != nil {
		t.Fatalf("road feature = %+v", road)
	}
	if road.Road.Ref != "A1" {
		t.Errorf("ref = %q, want A1", road.Road.Ref)
	}
	if road.Road.Class == 0 {
		t.Error("road class is unset")
	}
	if road.Road.Oneway != 1 {
		t.Errorf("oneway = %d, want forward (1)", road.Road.Oneway)
	}
	if road.Road.Name != (LocalizedNames{Official: "Main Road", Localized: "Главная дорога"}) {
		t.Errorf("name = %+v", road.Road.Name)
	}
	if road.Road.Street != (LocalizedNames{Official: "Central Street", Localized: "Центральная улица"}) {
		t.Errorf("street = %+v", road.Road.Street)
	}
	if road.Road.City != (LocalizedNames{Official: "Town", Localized: "Город"}) {
		t.Errorf("city = %+v", road.Road.City)
	}
	if len(road.Road.Nodes) != 2 {
		t.Fatalf("road nodes = %+v", road.Road.Nodes)
	}
	if !road.Road.Nodes[0].Found || road.Road.Nodes[0].Lon != 10 || road.Road.Nodes[0].Lat != 20 {
		t.Errorf("resolved node = %+v", road.Road.Nodes[0])
	}
	if road.Road.Nodes[1].Found || road.Road.Nodes[1].ID != 2 {
		t.Errorf("unresolved node = %+v, want id 2 without coordinates", road.Road.Nodes[1])
	}

	building := features[1]
	if building.ID != 11 || building.Building == nil || building.Road != nil {
		t.Fatalf("building feature = %+v", building)
	}
	if building.Building.HouseNumber != "7" {
		t.Errorf("house number = %q, want 7", building.Building.HouseNumber)
	}
	if building.Building.Name.Localized != "Здание" {
		t.Errorf("name = %+v", building.Building.Name)
	}
	if building.Building.City.Localized != "" {
		t.Errorf("city = %+v, want no localized city tag", building.Building.City)
	}
	if len(building.Building.WayNodes) != 2 || building.Building.Polygon != nil {
		t.Errorf("way building = %+v, want way nodes and no polygon", building.Building)
	}

	if raw.wayCalls != 1 {
		t.Errorf("way stream opened %d times, want 1", raw.wayCalls)
	}
	if raw.addressCalls != 0 || raw.relationCalls != 0 {
		t.Errorf("way projection scanned other streams: %+v", raw)
	}
}

func TestProjectRelationFeatures(t *testing.T) {
	poly := orb.MultiPolygon{{{{10, 10}, {11, 10}, {11, 11}, {10, 10}}}}
	raw := &fakeRaw{
		relations: []Relation{
			{
				Object: &osm.Relation{ID: 20, Tags: tags(
					"type", "multipolygon",
					"building", "yes",
					"addr:housenumber", "1",
					"addr:street", "Main Street",
					"addr:street:ru", "Главная улица",
					"name", "Mixed",
					"name:ru", "Смешанный",
					"addr:city", "Town",
				)},
				Kinds: RelationKinds(RelationBuilding),
			},
			{
				Object: &osm.Relation{ID: 21, Tags: tags(
					"type", "boundary",
					"landuse", "industrial",
					"name", "Factory",
					"addr:city", "Town",
				)},
				Kinds: RelationKinds(RelationArea),
			},
			{
				Object: &osm.Relation{ID: 22, Tags: tags(
					"type", "boundary",
					"boundary", "protected_area",
					"name", "Reserve",
				)},
				Kinds: RelationKinds(RelationArea),
			},
			{
				// Both roles keep both pointers; the generator applies the
				// area-over-building precedence.
				Object: &osm.Relation{ID: 23, Tags: tags(
					"type", "multipolygon",
					"landuse", "quarry",
					"building", "yes",
					"addr:housenumber", "2",
					"addr:street", "Quarry Road",
					"name", "Quarry",
				)},
				Kinds: RelationKinds(RelationBuilding) | RelationKinds(RelationArea),
			},
			{
				// A boundary building classified as a building but never
				// produced points in the generator.
				Object: &osm.Relation{ID: 24, Tags: tags(
					"type", "boundary",
					"building", "yes",
					"addr:housenumber", "3",
					"addr:street", "Boundary Street",
					"name", "Boundary Building",
				)},
				Kinds: RelationKinds(RelationBuilding),
			},
			{
				// A zone-only relation carries no projected feature but is
				// still yielded.
				Object: &osm.Relation{ID: 25, Tags: tags(
					"type", "boundary",
					"admin_level", "4",
					"name", "Region",
				)},
				Kinds: RelationKinds(RelationZone),
			},
		},
		polygons: map[int64]orb.MultiPolygon{
			20: poly,
			21: poly,
			22: poly,
			23: poly,
			24: poly,
		},
	}
	repo := NewProjector(raw, "ru")

	features := collectRelationFeatures(t, repo)
	if len(features) != 6 {
		t.Fatalf("got %d relation features, want 6", len(features))
	}

	building := features[0]
	if building.Building == nil || building.Area != nil {
		t.Fatalf("building feature = %+v", building)
	}
	if building.Building.HouseNumber != "1" || building.Building.Name.Localized != "Смешанный" {
		t.Errorf("building = %+v", building.Building)
	}
	if !building.Building.Polygon.Equal(poly) {
		t.Errorf("building polygon = %v, want %v", building.Building.Polygon, poly)
	}

	industrial := features[1]
	if industrial.Area == nil || industrial.Area.Kind != AreaIndustrial {
		t.Fatalf("industrial area = %+v", industrial)
	}
	if industrial.Area.Name.Official != "Factory" {
		t.Errorf("industrial name = %+v", industrial.Area.Name)
	}
	if !industrial.Area.Polygon.Equal(poly) {
		t.Errorf("industrial polygon = %v, want %v", industrial.Area.Polygon, poly)
	}

	protected := features[2]
	if protected.Area == nil || protected.Area.Kind != AreaProtected {
		t.Fatalf("protected area = %+v", protected)
	}

	mixed := features[3]
	if mixed.Building == nil || mixed.Area == nil {
		t.Fatalf("mixed relation = %+v, want both roles", mixed)
	}
	if mixed.Area.Kind != AreaIndustrial {
		t.Errorf("mixed area kind = %v, want industrial", mixed.Area.Kind)
	}

	boundary := features[4]
	if boundary.Building == nil || boundary.Area != nil {
		t.Fatalf("boundary building = %+v, want a building without an area", boundary)
	}
	if boundary.Building.Polygon != nil || boundary.Building.HouseNumber != "3" {
		t.Errorf("boundary building = %+v, want its address without a polygon", boundary.Building)
	}

	zoneOnly := features[5]
	if zoneOnly.Building != nil || zoneOnly.Area != nil {
		t.Errorf("zone-only relation = %+v, want no projected feature", zoneOnly)
	}

	if raw.relationCalls != 1 {
		t.Errorf("relation stream opened %d times, want 1", raw.relationCalls)
	}
	if raw.addressCalls != 0 || raw.wayCalls != 0 || raw.zoneCalls != 0 {
		t.Errorf("relation projection scanned other streams: %+v", raw)
	}
}

func TestProjectDelegation(t *testing.T) {
	zone := Zone{
		ID:    30,
		Kind:  ZoneRegion,
		Names: LocalizedNames{Official: "Region", Localized: "Регион"},
	}
	translation := NameTranslation{Official: "Main Street", Localized: "Главная улица"}
	raw := &fakeRaw{
		zones:        []Zone{zone},
		translations: []NameTranslation{translation},
		coords: map[osm.NodeID]NodeCoord{
			7: {Lon: 1, Lat: 2, Found: true},
		},
	}
	repo := NewProjector(raw, "ru")

	zones := 0
	for got, err := range repo.IterZones() {
		if err != nil {
			t.Fatalf("IterZones: %v", err)
		}
		zones++
		if got.ID != zone.ID || got.Kind != zone.Kind || got.Names != zone.Names {
			t.Errorf("zone = %+v, want %+v", got, zone)
		}
	}
	if zones != 1 {
		t.Errorf("got %d zones, want 1", zones)
	}

	translations := 0
	for got, err := range repo.IterTranslations() {
		if err != nil {
			t.Fatalf("IterTranslations: %v", err)
		}
		translations++
		if got != translation {
			t.Errorf("translation = %+v, want %+v", got, translation)
		}
	}
	if translations != 1 {
		t.Errorf("got %d translations, want 1", translations)
	}

	coords := make([]NodeCoord, 1)
	if err := repo.NodeCoords([]osm.NodeID{7}, coords); err != nil {
		t.Fatalf("NodeCoords: %v", err)
	}
	if coords[0] != (NodeCoord{Lon: 1, Lat: 2, Found: true}) {
		t.Errorf("coords = %+v", coords[0])
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if raw.closeCalls != 1 {
		t.Errorf("raw Close called %d times, want 1", raw.closeCalls)
	}
	if raw.zoneCalls != 1 || raw.translationCalls != 1 {
		t.Errorf("delegated streams opened %d and %d times, want 1 each",
			raw.zoneCalls, raw.translationCalls)
	}
}

func TestProjectorRelationPolygonError(t *testing.T) {
	raw := &fakeRaw{
		relations: []Relation{{
			Object: &osm.Relation{ID: 40, Tags: tags(
				"type", "boundary",
				"landuse", "industrial",
				"name", "No Geometry",
			)},
			Kinds: RelationKinds(RelationArea),
		}},
		// No polygon recorded: RelationPolygon reports ErrNotFound.
	}
	repo := NewProjector(raw, "")

	features := collectRelationFeatures(t, repo)
	if len(features) != 1 {
		t.Fatalf("got %d features, want 1", len(features))
	}
	if features[0].Area == nil || features[0].Area.Polygon != nil {
		t.Errorf("area = %+v, want a feature with no polygon", features[0].Area)
	}
}
