package osmrepo

import (
	"slices"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

func tags(kv ...string) osm.Tags {
	if len(kv)%2 != 0 {
		panic("tags: odd number of arguments")
	}
	out := make(osm.Tags, 0, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		out = append(out, osm.Tag{Key: kv[i], Value: kv[i+1]})
	}
	return out
}

func TestIsAddressBuilding(t *testing.T) {
	cases := []struct {
		name string
		tags osm.Tags
		want bool
	}{
		{"complete", tags("building", "yes", "addr:housenumber", "1", "addr:street", "A"), true},
		{"no building", tags("addr:housenumber", "1", "addr:street", "A"), false},
		{"no house number", tags("building", "yes", "addr:street", "A"), false},
		{"no street", tags("building", "yes", "addr:housenumber", "1"), false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAddressBuilding(tc.tags); got != tc.want {
				t.Errorf("IsAddressBuilding = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsRoadHighway(t *testing.T) {
	for _, class := range []string{
		"motorway", "trunk", "primary", "secondary", "tertiary", "residential", "unclassified",
	} {
		if !IsRoadHighway(tags("highway", class)) {
			t.Errorf("IsRoadHighway(%q) = false, want true", class)
		}
	}
	for _, class := range []string{"service", "footway", "path", "bus_stop", ""} {
		if IsRoadHighway(tags("highway", class)) {
			t.Errorf("IsRoadHighway(%q) = true, want false", class)
		}
	}
	if IsRoadHighway(nil) {
		t.Error("IsRoadHighway(empty) = true, want false")
	}
}

func TestClassifyWay(t *testing.T) {
	cases := []struct {
		name string
		tags osm.Tags
		kind WayKind
		ok   bool
	}{
		{
			name: "address building",
			tags: tags("building", "yes", "addr:housenumber", "1", "addr:street", "A"),
			kind: WayBuilding,
			ok:   true,
		},
		{
			name: "building wins over highway",
			tags: tags("building", "yes", "addr:housenumber", "1", "addr:street", "A", "highway", "residential"),
			kind: WayBuilding,
			ok:   true,
		},
		{
			name: "road",
			tags: tags("highway", "primary"),
			kind: WayRoad,
			ok:   true,
		},
		{
			name: "plain building",
			tags: tags("building", "yes"),
		},
		{
			name: "unclassified highway value",
			tags: tags("highway", "service"),
		},
		{
			name: "empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := ClassifyWay(tc.tags)
			if kind != tc.kind || ok != tc.ok {
				t.Errorf("ClassifyWay = %v, %v; want %v, %v", kind, ok, tc.kind, tc.ok)
			}
		})
	}
}

func TestClassifyRelation(t *testing.T) {
	cases := []struct {
		name string
		tags osm.Tags
		want RelationKinds
	}{
		{
			name: "industrial area",
			tags: tags("type", "multipolygon", "landuse", "industrial"),
			want: RelationKinds(RelationArea),
		},
		{
			name: "quarry area",
			tags: tags("type", "boundary", "landuse", "quarry"),
			want: RelationKinds(RelationArea),
		},
		{
			name: "protected area",
			tags: tags("type", "boundary", "boundary", "protected_area"),
			want: RelationKinds(RelationArea),
		},
		{
			name: "country",
			tags: tags("type", "boundary", "boundary", "administrative", "admin_level", "2"),
			want: RelationKinds(RelationZone),
		},
		{
			name: "region",
			tags: tags("type", "boundary", "boundary", "administrative", "admin_level", "4"),
			want: RelationKinds(RelationZone),
		},
		{
			name: "place",
			tags: tags("type", "multipolygon", "place", "city"),
			want: RelationKinds(RelationZone),
		},
		{
			name: "address building",
			tags: tags(
				"type", "multipolygon", "building", "yes",
				"addr:housenumber", "1", "addr:street", "A",
			),
			want: RelationKinds(RelationBuilding),
		},
		{
			name: "building and region",
			tags: tags(
				"type", "multipolygon", "building", "yes",
				"addr:housenumber", "1", "addr:street", "A",
				"admin_level", "4",
			),
			want: RelationKinds(RelationBuilding) | RelationKinds(RelationZone),
		},
		{
			name: "protected area and place",
			tags: tags("type", "boundary", "boundary", "protected_area", "place", "village"),
			want: RelationKinds(RelationArea) | RelationKinds(RelationZone),
		},
		{
			name: "all geography kinds",
			tags: tags(
				"type", "boundary", "landuse", "quarry", "boundary", "protected_area",
				"building", "yes", "addr:housenumber", "1", "addr:street", "A",
				"admin_level", "2",
			),
			want: RelationKinds(RelationArea) | RelationKinds(RelationBuilding) | RelationKinds(RelationZone),
		},
		{
			name: "associated street translation",
			tags: tags("type", "associatedStreet"),
		},
		{
			name: "route translation",
			tags: tags("type", "route"),
		},
		{
			name: "old type=building route is dead",
			tags: tags("type", "building", "route", "road", "network", "national"),
		},
		{
			name: "tags on the wrong type",
			tags: tags("type", "site", "boundary", "protected_area", "admin_level", "4"),
		},
		{
			name: "empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyRelation(tc.tags); got != tc.want {
				t.Errorf("ClassifyRelation = %b, want %b", got, tc.want)
			}
		})
	}
}

func TestRelationKindsHas(t *testing.T) {
	kinds := RelationKinds(RelationZone) | RelationKinds(RelationArea)
	if !kinds.Has(RelationZone) || !kinds.Has(RelationArea) {
		t.Errorf("%b does not have its own kinds", kinds)
	}
	if kinds.Has(RelationBuilding) {
		t.Errorf("%b unexpectedly has an unset kind", kinds)
	}
	if RelationKinds(0).Has(RelationZone) {
		t.Error("zero kinds have a kind set")
	}
}

func TestLocalizedPair(t *testing.T) {
	cases := []struct {
		name   string
		tags   osm.Tags
		locale string
		want   NameTranslation
		ok     bool
	}{
		{
			name:   "present",
			tags:   tags("name", "Moscow", "name:ru", "Москва", "name:en", "Moscow"),
			locale: "ru",
			want:   NameTranslation{Official: "Moscow", Localized: "Москва"},
			ok:     true,
		},
		{
			name:   "missing locale",
			tags:   tags("name", "Moscow", "name:ru", "Москва"),
			locale: "be",
		},
		{
			name:   "missing official name",
			tags:   tags("name:ru", "Москва"),
			locale: "ru",
		},
		{
			name:   "missing localized name",
			tags:   tags("name", "Moscow"),
			locale: "ru",
		},
		{
			name:   "same value",
			tags:   tags("name", "Moscow", "name:en", "Moscow"),
			locale: "en",
		},
		{
			name:   "empty locale",
			tags:   tags("name", "Moscow", "name:ru", "Москва"),
			locale: "",
		},
		{
			name:   "empty tags",
			tags:   nil,
			locale: "ru",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := LocalizedPair(tc.tags, tc.locale)
			if got != tc.want || ok != tc.ok {
				t.Errorf("LocalizedPair = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// fakeWays is a WayGetter over a map.
type fakeWays map[osm.WayID]*osm.Way

func (f fakeWays) GetWay(id osm.WayID) (*osm.Way, error) {
	way, ok := f[id]
	if !ok {
		return nil, ErrNotFound
	}
	return way, nil
}

// fakeNodeCoords is a NodeCoordsGetter over a map.
type fakeNodeCoords map[osm.NodeID]NodeCoord

func (f fakeNodeCoords) NodeCoords(ids []osm.NodeID, dst []NodeCoord) error {
	for i, id := range ids {
		dst[i] = f[id]
	}
	return nil
}

func wayWithNodes(id osm.WayID, ids ...osm.NodeID) *osm.Way {
	nodes := make(osm.WayNodes, len(ids))
	for i, nodeID := range ids {
		nodes[i] = osm.WayNode{ID: nodeID}
	}
	return &osm.Way{ID: id, Nodes: nodes}
}

func TestBuildPolygon(t *testing.T) {
	// (0,0) means "no coordinates" to the resolver, so the fixture is
	// shifted away from null island like real data.
	coords := fakeNodeCoords{
		1: {Lon: 10, Lat: 10, Found: true},
		2: {Lon: 11, Lat: 10, Found: true},
		3: {Lon: 11, Lat: 11, Found: true},
		4: {Lon: 10, Lat: 11, Found: true},
	}
	ways := fakeWays{
		10: wayWithNodes(10, 1, 2, 3),
		11: wayWithNodes(11, 3, 4, 1),
	}

	members := osm.Members{
		{Type: osm.TypeWay, Ref: 10, Role: "outer"},
		{Type: osm.TypeWay, Ref: 11, Role: "outer"},
	}

	poly, err := BuildPolygon(members, ways, coords)
	if err != nil {
		t.Fatalf("BuildPolygon: %v", err)
	}
	if len(poly) != 1 {
		t.Fatalf("got %d polygons, want 1", len(poly))
	}
	want := orb.Ring{{10, 10}, {11, 10}, {11, 11}, {10, 11}, {10, 10}}
	got := poly[0][0]
	if len(got) != len(want) {
		t.Fatalf("ring = %v, want %v", got, want)
	}
	// The joined ring may start at any vertex of the same cycle; compare the
	// unique vertices without the repeated closing one.
	gotCycle, wantCycle := got[:len(got)-1], want[:len(want)-1]
	start := slices.Index(gotCycle, wantCycle[0])
	if start < 0 {
		t.Fatalf("ring = %v, want a rotation of %v", got, want)
	}
	for i := range wantCycle {
		if gotCycle[(start+i)%len(gotCycle)] != wantCycle[i] {
			t.Fatalf("ring = %v, want a rotation of %v", got, want)
		}
	}
}

func TestBuildPolygonUsesWayCoordinates(t *testing.T) {
	// A way whose nodes carry their own coordinates (Postpass) needs no node
	// lookup at all.
	way := &osm.Way{ID: 10, Nodes: osm.WayNodes{
		{ID: 1, Lon: 10, Lat: 10},
		{ID: 2, Lon: 11, Lat: 10},
		{ID: 3, Lon: 11, Lat: 11},
		{ID: 4, Lon: 10, Lat: 11},
		{ID: 1, Lon: 10, Lat: 10},
	}}
	ways := fakeWays{10: way}
	nodes := fakeNodeCoords{}

	poly, err := BuildPolygon(osm.Members{{Type: osm.TypeWay, Ref: 10, Role: "outer"}}, ways, nodes)
	if err != nil {
		t.Fatalf("BuildPolygon: %v", err)
	}
	if len(poly) != 1 || len(poly[0][0]) != 5 {
		t.Fatalf("polygon = %v, want one 5-point ring", poly)
	}
}

func TestBuildPolygonSkipsMissingWays(t *testing.T) {
	ways := fakeWays{}
	_, err := BuildPolygon(osm.Members{{Type: osm.TypeWay, Ref: 99, Role: "outer"}}, ways, fakeNodeCoords{})
	if err == nil {
		t.Fatal("BuildPolygon succeeded, want an error for a relation without usable ways")
	}
}

func TestBuildPolygonSkipsUnclosedRings(t *testing.T) {
	coords := fakeNodeCoords{
		1: {Lon: 10, Lat: 10, Found: true},
		2: {Lon: 11, Lat: 10, Found: true},
	}
	ways := fakeWays{10: wayWithNodes(10, 1, 2)}

	_, err := BuildPolygon(osm.Members{{Type: osm.TypeWay, Ref: 10, Role: "outer"}}, ways, coords)
	if err == nil {
		t.Fatal("BuildPolygon succeeded, want an error for an unclosed ring")
	}
}

func TestBuildPolygonInnerRing(t *testing.T) {
	coords := fakeNodeCoords{
		1: {Lon: 10, Lat: 10, Found: true},
		2: {Lon: 14, Lat: 10, Found: true},
		3: {Lon: 14, Lat: 14, Found: true},
		4: {Lon: 10, Lat: 14, Found: true},
		5: {Lon: 11, Lat: 11, Found: true},
		6: {Lon: 12, Lat: 11, Found: true},
		7: {Lon: 12, Lat: 12, Found: true},
		8: {Lon: 11, Lat: 12, Found: true},
	}
	ways := fakeWays{
		10: wayWithNodes(10, 1, 2, 3, 4, 1),
		11: wayWithNodes(11, 5, 6, 7, 8, 5),
	}
	members := osm.Members{
		{Type: osm.TypeWay, Ref: 10, Role: "outer"},
		{Type: osm.TypeWay, Ref: 11, Role: "inner"},
	}

	poly, err := BuildPolygon(members, ways, coords)
	if err != nil {
		t.Fatalf("BuildPolygon: %v", err)
	}
	if len(poly) != 1 {
		t.Fatalf("got %d polygons, want 1", len(poly))
	}
	if len(poly[0]) != 2 {
		t.Fatalf("got %d rings, want outer and inner", len(poly[0]))
	}
	if !slices.Contains(poly[0][0], orb.Point{10, 10}) {
		t.Errorf("outer ring = %v, missing the outer vertices", poly[0][0])
	}
	if !slices.Contains(poly[0][1], orb.Point{11, 11}) {
		t.Errorf("inner ring = %v, missing the inner vertices", poly[0][1])
	}
}

func TestBuildPolygonReportsMissingNodes(t *testing.T) {
	// The missing node is skipped; the remaining vertices still close a
	// triangle.
	coords := fakeNodeCoords{
		1: {Lon: 10, Lat: 10, Found: true},
		2: {Lon: 14, Lat: 10, Found: true},
		4: {Lon: 10, Lat: 14, Found: true},
	}
	ways := fakeWays{10: wayWithNodes(10, 1, 2, 3, 4, 1)}

	poly, err := BuildPolygon(osm.Members{{Type: osm.TypeWay, Ref: 10, Role: "outer"}}, ways, coords)
	if err != nil {
		t.Fatalf("BuildPolygon: %v", err)
	}
	if len(poly) != 1 || len(poly[0][0]) != 4 {
		t.Fatalf("polygon = %v, want one 4-point closed ring", poly)
	}
}

var _ WayGetter = fakeWays{}
var _ NodeCoordsGetter = fakeNodeCoords{}

func TestClassifyZone(t *testing.T) {
	cases := []struct {
		name string
		tags osm.Tags
		kind ZoneKind
		ok   bool
	}{
		{
			name: "country",
			tags: tags("type", "boundary", "boundary", "administrative", "admin_level", "2"),
			kind: ZoneCountry,
			ok:   true,
		},
		{
			name: "region",
			tags: tags("type", "boundary", "boundary", "administrative", "admin_level", "4"),
			kind: ZoneRegion,
			ok:   true,
		},
		{
			name: "country precedence over place",
			tags: tags("type", "boundary", "admin_level", "2", "place", "city"),
			kind: ZoneCountry,
			ok:   true,
		},
		{
			name: "region precedence over place",
			tags: tags("type", "multipolygon", "admin_level", "4", "place", "village"),
			kind: ZoneRegion,
			ok:   true,
		},
		{
			name: "other admin level falls through to place",
			tags: tags("type", "boundary", "admin_level", "5", "place", "city"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "place city",
			tags: tags("type", "multipolygon", "place", "city"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "place town",
			tags: tags("type", "multipolygon", "place", "town"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "place village",
			tags: tags("type", "boundary", "place", "village"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "place hamlet",
			tags: tags("type", "multipolygon", "place", "hamlet"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "place isolated dwelling",
			tags: tags("type", "multipolygon", "place", "isolated_dwelling"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "place farm",
			tags: tags("type", "multipolygon", "place", "farm"),
			kind: ZonePlace,
			ok:   true,
		},
		{
			name: "missing type",
			tags: tags("admin_level", "2", "place", "city"),
		},
		{
			name: "wrong type",
			tags: tags("type", "site", "admin_level", "2", "place", "city"),
		},
		{
			name: "translation type",
			tags: tags("type", "associatedStreet", "place", "city"),
		},
		{
			name: "zone tags without admin or place",
			tags: tags("type", "boundary", "boundary", "administrative", "name", "Nowhere"),
		},
		{
			name: "other place value",
			tags: tags("type", "multipolygon", "place", "suburb"),
		},
		{
			name: "empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := ClassifyZone(tc.tags)
			if kind != tc.kind || ok != tc.ok {
				t.Errorf("ClassifyZone = %v, %v; want %v, %v", kind, ok, tc.kind, tc.ok)
			}
		})
	}
}
