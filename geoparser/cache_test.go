package geoparser

import (
	"iter"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// zoneTestSource is a repository with only translations and zones.
type zoneTestSource struct {
	emptySource
	relations []osmrepo.Relation
	zones     []osmrepo.Zone
}

func (s zoneTestSource) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	return func(yield func(osmrepo.Relation, error) bool) {
		for _, rel := range s.relations {
			if !yield(rel, nil) {
				return
			}
		}
	}
}

func (s zoneTestSource) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(yield func(osmrepo.Zone, error) bool) {
		for _, zone := range s.zones {
			if !yield(zone, nil) {
				return
			}
		}
	}
}

func (s zoneTestSource) Counts() osmrepo.Counts {
	return osmrepo.Counts{
		ZoneRelations:        int64(len(s.zones)),
		TranslationRelations: int64(len(s.relations)),
	}
}

func squareBound(minLon, minLat, maxLon, maxLat float64) orb.MultiPolygon {
	return orb.MultiPolygon{{{
		{minLon, minLat},
		{maxLon, minLat},
		{maxLon, maxLat},
		{minLon, maxLat},
		{minLon, minLat},
	}}}
}

func TestFillRelCacheZones(t *testing.T) {
	// A ring with a collinear point on every edge: the output zone is
	// simplified, while the border tree and the source keep the full ring.
	fullRegion := orb.MultiPolygon{{{
		{0, 0}, {0.5, 0}, {1, 0}, {1, 0.5}, {1, 1},
		{0.5, 1}, {0, 1}, {0, 0.5}, {0, 0},
	}}}

	source := zoneTestSource{
		relations: []osmrepo.Relation{
			{Object: &osm.Relation{ID: 1, Tags: osm.Tags{
				{Key: "type", Value: "route"},
				{Key: "name", Value: "Region Two"},
				{Key: "name:ru", Value: "Первый"},
			}}, Kinds: osmrepo.RelationKinds(osmrepo.RelationTranslation)},
			{Object: &osm.Relation{ID: 2, Tags: osm.Tags{
				{Key: "type", Value: "route"},
				{Key: "name", Value: "Region Two"},
				{Key: "name:ru", Value: "Второй"},
			}}, Kinds: osmrepo.RelationKinds(osmrepo.RelationTranslation)},
		},
		zones: []osmrepo.Zone{
			{
				ID:      10,
				Kind:    osmrepo.ZoneRegion,
				Tags:    osm.Tags{{Key: "type", Value: "boundary"}, {Key: "name", Value: "Region"}, {Key: "name:ru", Value: "Регион-тег"}},
				Polygon: fullRegion,
			},
			{
				ID:      20,
				Kind:    osmrepo.ZoneCountry,
				Tags:    osm.Tags{{Key: "type", Value: "boundary"}, {Key: "name", Value: "Country"}, {Key: "name:ru", Value: "Страна"}},
				Polygon: squareBound(5, 5, 6, 6),
			},
			{
				ID:      30,
				Kind:    osmrepo.ZonePlace,
				Tags:    osm.Tags{{Key: "type", Value: "multipolygon"}, {Key: "name", Value: "Place"}},
				Polygon: squareBound(3, 3, 4, 4),
			},
			{
				ID:      40,
				Kind:    osmrepo.ZoneRegion,
				Tags:    osm.Tags{{Key: "type", Value: "boundary"}, {Key: "name", Value: "Region Two"}},
				Polygon: squareBound(10, 10, 11, 11),
			},
			{
				ID:      50,
				Kind:    osmrepo.ZonePlace,
				Tags:    osm.Tags{{Key: "type", Value: "multipolygon"}},
				Polygon: squareBound(20, 20, 21, 21),
			},
		},
	}

	config := ConfigDefault()
	config.PreferredLocalization = "ru"
	gen, err := NewGeoGen(source, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := gen.fillRelCache(nil); err != nil {
		t.Fatalf("fillRelCache: %v", err)
	}

	if got := len(gen.regions); got != 2 {
		t.Fatalf("got %d regions, want 2", got)
	}
	if got := len(gen.countries); got != 1 {
		t.Fatalf("got %d countries, want 1", got)
	}

	// Regions come first, each in zone order, then countries.
	if got, want := gen.regions[0].Name, "Регион-тег"; got != want {
		t.Errorf("region 10 name = %q, want the zone tag %q", got, want)
	}
	// The translation relation wins the conflict of the two relations for
	// the same official name: the first in source order.
	if got, want := gen.regions[1].Name, "Первый"; got != want {
		t.Errorf("region 40 name = %q, want %q", got, want)
	}
	if gen.localizationConflicts != 1 {
		t.Errorf("localization conflicts = %d, want 1", gen.localizationConflicts)
	}
	if got, want := gen.countries[0].Name, "Страна"; got != want {
		t.Errorf("country 20 name = %q, want %q", got, want)
	}

	// The output zone is simplified, the source polygon is not mutated.
	gotRing := gen.regions[0].Polygon[0][0]
	if len(gotRing) != 5 {
		t.Errorf("simplified region ring has %d points, want 5: %v", len(gotRing), gotRing)
	}
	if got := len(source.zones[0].Polygon[0][0]); got != 9 {
		t.Errorf("source region ring has %d points after fillRelCache, want the full 9", got)
	}

	// Places feed the place border tree and produce no zone; the border tree
	// keeps the official name.
	if name, ok := gen.placeIndex.QueryPoint(orb.Point{3.5, 3.5}); !ok || name != "Place" {
		t.Errorf("place border lookup = %q, %v; want Place", name, ok)
	}
	if name, ok := gen.regionIndex.QueryPoint(orb.Point{0.5, 0.5}); !ok || name != "Region" {
		t.Errorf("region border lookup = %q, %v; want Region", name, ok)
	}
	// Countries have no border tree.
	if name, ok := gen.regionIndex.QueryPoint(orb.Point{5.5, 5.5}); ok {
		t.Errorf("country point resolved through the region tree as %q", name)
	}
}
