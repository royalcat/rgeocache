package postpass

import (
	"iter"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// domainQueryLog counts the requests of each Postpass stream.
type domainQueryLog struct {
	mu     sync.Mutex
	counts map[string]int
}

func newDomainQueryLog() *domainQueryLog {
	return &domainQueryLog{counts: make(map[string]int)}
}

func (l *domainQueryLog) record(kind string) {
	l.mu.Lock()
	l.counts[kind]++
	l.mu.Unlock()
}

func (l *domainQueryLog) get(kind string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[kind]
}

// domainQueryKind classifies one query by the stream it reads. It extends the
// way classifier with the node, relation, zone and translation streams.
func domainQueryKind(sql string) string {
	switch {
	case strings.Contains(sql, "FROM planet_osm_rels"):
		return "localization"
	case strings.Contains(sql, "FROM postpass_point"):
		return "node"
	case strings.Contains(sql, "FROM postpass_line"):
		return "line"
	case strings.Contains(sql, "FROM postpass_polygon p") && strings.Contains(sql, "p.osm_type = 'R'"):
		if strings.Contains(sql, "p.tags->>'landuse'") {
			return "geometry"
		}
		return "zone"
	case strings.Contains(sql, "FROM postpass_polygon p"):
		return "polygon"
	default:
		return "other"
	}
}

// serveDomainRows starts a stateless Postpass endpoint: every request for a
// stream answers with the same rows, so several full iterations can read the
// same data in the same order.
func serveDomainRows(t *testing.T, rows map[string][]string) (*httptest.Server, *domainQueryLog) {
	t.Helper()
	log := newDomainQueryLog()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		kind := domainQueryKind(req.data)
		log.record(kind)
		writePostpass(t, w, testTimestamp, rows[kind]...)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

// domainRows is the fixture shared by the native-vs-adaptor tests: localized
// address data, a road, a way building, every relation feature, the zone
// stream and a translation pair.
func domainRows(t *testing.T) map[string][]string {
	t.Helper()

	poly := orb.MultiPolygon{{{{1, 1}, {2, 1}, {2, 2}, {1, 1}}}}
	return map[string][]string{
		"node": {
			nodeJSON(1, 10, 20, `{"building":"yes","addr:housenumber":"12",`+
				`"addr:street":"Main Street","addr:street:ru":"Главная улица",`+
				`"addr:city":"Town","addr:city:ru":"Город",`+
				`"name":"House","name:ru":"Дом"}`),
		},
		"line": {
			iterWayRow(t, 10, []int64{101, 102}, map[string]string{
				"highway": "primary", "ref": "A1",
				"name": "Main Road", "name:ru": "Главная дорога",
				"addr:street": "Central Street", "addr:street:ru": "Центральная улица",
				"addr:city": "Town", "addr:city:ru": "Город",
				"oneway": "yes",
			}, orb.LineString{{1, 1}, {2, 2}}),
		},
		"polygon": {
			iterWayRow(t, 11, []int64{111, 112, 113, 111}, map[string]string{
				"building": "yes", "addr:housenumber": "7",
				"addr:street": "Main Street", "addr:street:ru": "Главная улица",
				"addr:city": "Town",
				"name":      "Building", "name:ru": "Здание",
			}, orb.Polygon{{{1, 1}, {2, 1}, {2, 2}, {1, 1}}}),
		},
		"geometry": {
			// Both a building and an area: keep both projected records.
			geometryRelationRow(t, 20, map[string]string{
				"building": "yes", "landuse": "quarry",
				"addr:housenumber": "1", "addr:street": "Quarry Road",
				"addr:street:ru": "Карьерная улица",
				"name":           "Mixed", "name:ru": "Смешанный",
				"addr:city": "Town",
			}, poly),
			geometryRelationRow(t, 21, map[string]string{
				"landuse": "industrial", "name": "Factory",
			}, poly),
			// A boundary building has an address but, like the generator,
			// produces no polygon.
			geometryRelationRow(t, 22, map[string]string{
				"type": "boundary", "building": "yes",
				"addr:housenumber": "3", "addr:street": "Boundary Street",
				"name": "Boundary Building",
			}, poly),
			// A zone-only row is still yielded with neither pointer set.
			geometryRelationRow(t, 23, map[string]string{
				"admin_level": "4", "name": "Region", "name:ru": "Регион",
			}, poly),
		},
		"zone": {
			geometryRelationRow(t, 30, map[string]string{
				"admin_level": "2", "name": "Country", "name:ru": "Страна",
			}, poly),
			geometryRelationRow(t, 31, map[string]string{"place": "city", "name": "City"}, poly),
		},
		"localization": {
			localizationRelationRow(t, 40, map[string]string{
				"type": "associatedStreet", "name": "Main Street", "name:ru": "Главная улица",
			}),
			// An equal pair yields no translation but still pages.
			localizationRelationRow(t, 41, map[string]string{
				"type": "route", "name": "Same", "name:ru": "Same",
			}),
		},
	}
}

func collectDomain[T any](t *testing.T, seq iter.Seq2[T, error]) []T {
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

// TestNativeDomainMatchesProjector pins the native Postpass projection to the
// adapter's output: for the same responses and order, every domain stream
// yields identical records.
func TestNativeDomainMatchesProjector(t *testing.T) {
	srv, _ := serveDomainRows(t, domainRows(t))
	native := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })
	adapted := osmrepo.NewProjector(native, "ru")

	t.Run("address points", func(t *testing.T) {
		got := collectDomain(t, native.IterAddressPoints())
		want := collectDomain(t, adapted.IterAddressPoints())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native address points = %+v, want the adapter's %+v", got, want)
		}
		if len(got) != 1 {
			t.Fatalf("address points = %d, want 1", len(got))
		}
		point := got[0]
		if point.Name != (osmrepo.LocalizedNames{Official: "House", Localized: "Дом"}) ||
			point.Street != (osmrepo.LocalizedNames{Official: "Main Street", Localized: "Главная улица"}) ||
			point.City != (osmrepo.LocalizedNames{Official: "Town", Localized: "Город"}) ||
			point.HouseNumber != "12" {
			t.Errorf("address point = %+v", point)
		}
	})

	t.Run("way features", func(t *testing.T) {
		got := collectDomain(t, native.IterWayFeatures())
		want := collectDomain(t, adapted.IterWayFeatures())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native way features = %+v, want the adapter's %+v", got, want)
		}
		if len(got) != 2 {
			t.Fatalf("way features = %d, want the road and the building", len(got))
		}

		road := got[0]
		if road.ID != 10 || road.Road == nil || road.Building != nil {
			t.Fatalf("road feature = %+v", road)
		}
		if road.Road.Ref != "A1" || road.Road.Oneway != 1 {
			t.Errorf("road = %+v, want ref A1 and forward oneway", road.Road)
		}
		if len(road.Road.Nodes) != 2 || !road.Road.Nodes[0].Found {
			t.Errorf("road nodes = %+v, want the way's coordinates", road.Road.Nodes)
		}

		building := got[1]
		if building.ID != 11 || building.Building == nil || building.Road != nil {
			t.Fatalf("building feature = %+v", building)
		}
		if building.Building.HouseNumber != "7" ||
			building.Building.Name.Localized != "Здание" ||
			len(building.Building.WayNodes) != 4 {
			t.Errorf("way building = %+v", building.Building)
		}
	})

	t.Run("relation features", func(t *testing.T) {
		got := collectDomain(t, native.IterRelationFeatures())
		want := collectDomain(t, adapted.IterRelationFeatures())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native relation features = %+v, want the adapter's %+v", got, want)
		}
		if len(got) != 4 {
			t.Fatalf("relation features = %d, want 4", len(got))
		}

		mixed := got[0]
		if mixed.Building == nil || mixed.Area == nil {
			t.Fatalf("mixed relation = %+v, want both roles", mixed)
		}
		if mixed.Area.Kind != osmrepo.AreaIndustrial {
			t.Errorf("mixed area kind = %v, want industrial", mixed.Area.Kind)
		}
		if mixed.Building.Polygon == nil || mixed.Area.Polygon == nil {
			t.Errorf("mixed polygons = building %v, area %v; want the stored geometry",
				mixed.Building.Polygon, mixed.Area.Polygon)
		}

		if got[1].Area == nil || got[1].Area.Kind != osmrepo.AreaIndustrial {
			t.Errorf("industrial area = %+v", got[1].Area)
		}
		if got[2].Building == nil || got[2].Building.Polygon != nil {
			t.Errorf("boundary building = %+v, want an address without a polygon", got[2].Building)
		}
		if got[3].Building != nil || got[3].Area != nil {
			t.Errorf("zone-only feature = %+v, want no projected record", got[3])
		}
	})

	t.Run("zones", func(t *testing.T) {
		got := collectDomain(t, native.IterZones())
		want := collectDomain(t, adapted.IterZones())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native zones = %+v, want the adapter's %+v", got, want)
		}
		if len(got) != 2 {
			t.Fatalf("zones = %d, want 2", len(got))
		}
		if got[0].Kind != osmrepo.ZoneCountry || got[0].Names.Localized != "Страна" {
			t.Errorf("country zone = %+v", got[0])
		}
		if got[1].Kind != osmrepo.ZonePlace {
			t.Errorf("place zone = %+v", got[1])
		}
	})

	t.Run("translations", func(t *testing.T) {
		got := collectDomain(t, native.IterTranslations())
		want := collectDomain(t, adapted.IterTranslations())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native translations = %+v, want the adapter's %+v", got, want)
		}
		wantTranslation := osmrepo.NameTranslation{Official: "Main Street", Localized: "Главная улица"}
		if len(got) != 1 || got[0] != wantTranslation {
			t.Fatalf("translations = %+v, want %+v", got, wantTranslation)
		}
	})
}

// TestNativeDomainScansRawStreamOnce guards the stream wrapping: one projected
// stream opens exactly the raw stream it projects, never two.
func TestNativeDomainScansRawStreamOnce(t *testing.T) {
	rows := domainRows(t)

	newRepo := func(t *testing.T) (*Repository, *domainQueryLog) {
		t.Helper()
		srv, log := serveDomainRows(t, rows)
		repo := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })
		return repo, log
	}

	t.Run("address points", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterAddressPoints())
		if log.get("node") != 1 {
			t.Fatalf("node queries = %d, want 1", log.get("node"))
		}
		for _, kind := range []string{"line", "polygon", "geometry", "zone", "localization"} {
			if got := log.get(kind); got != 0 {
				t.Errorf("%s queries = %d, want 0", kind, got)
			}
		}
	})

	t.Run("way features", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterWayFeatures())
		if log.get("line") != 1 || log.get("polygon") != 1 {
			t.Fatalf("way queries = line %d, polygon %d; want 1 each", log.get("line"), log.get("polygon"))
		}
		for _, kind := range []string{"node", "geometry", "zone", "localization"} {
			if got := log.get(kind); got != 0 {
				t.Errorf("%s queries = %d, want 0", kind, got)
			}
		}
	})

	t.Run("relation features", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterRelationFeatures())
		if log.get("geometry") != 1 {
			t.Fatalf("geometry queries = %d, want 1", log.get("geometry"))
		}
		for _, kind := range []string{"node", "line", "polygon", "zone", "localization"} {
			if got := log.get(kind); got != 0 {
				t.Errorf("%s queries = %d, want 0", kind, got)
			}
		}
	})

	t.Run("zones", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterZones())
		if log.get("zone") != 1 {
			t.Fatalf("zone queries = %d, want 1", log.get("zone"))
		}
		if log.get("geometry") != 0 {
			t.Errorf("geometry queries = %d, want 0", log.get("geometry"))
		}
	})

	t.Run("translations", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterTranslations())
		if log.get("localization") != 1 {
			t.Fatalf("localization queries = %d, want 1", log.get("localization"))
		}
	})
}
