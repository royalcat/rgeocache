package overpass

import (
	"iter"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// domainScanLog counts the requests of each Overpass stream.
type domainScanLog struct {
	mu     sync.Mutex
	counts map[string]int
}

func newDomainScanLog() *domainScanLog {
	return &domainScanLog{counts: make(map[string]int)}
}

func (l *domainScanLog) record(kind string) {
	l.mu.Lock()
	l.counts[kind]++
	l.mu.Unlock()
}

func (l *domainScanLog) get(kind string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[kind]
}

// domainQueryKind classifies one Overpass QL program by the stream it reads.
func domainQueryKind(ql string) string {
	switch {
	case strings.Contains(ql, "is_in("):
		return "zone sample"
	case strings.Contains(ql, "out tags"):
		return "translation"
	case strings.Contains(ql, "rel(id:"):
		return "zone fetch"
	case strings.Contains(ql, "out ids"):
		return "zone margin"
	case strings.Contains(ql, "way(r)"):
		return "geometry"
	case strings.Contains(ql, `node["addr:housenumber"]`):
		return "address"
	case strings.Contains(ql, `way["highway"`):
		return "way"
	default:
		return "other"
	}
}

// serveDomainResponses starts a stateless Overpass endpoint: every request for a
// stream answers with the same elements, so several full iterations can read the
// same data in the same order.
func serveDomainResponses(t *testing.T, rows map[string][]string) (*httptest.Server, *domainScanLog) {
	t.Helper()
	log := newDomainScanLog()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		kind := domainQueryKind(req.data)
		log.record(kind)
		elements, ok := rows[kind]
		if !ok {
			t.Errorf("unexpected %s query: %s", kind, req.data)
		}
		writeOverpass(t, w, testTimestamp, elements...)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

// domainRows is the fixture shared by the native-vs-adapter tests: localized
// address data, a road, a way building, every relation feature, the zone stream
// and translation pairs (deliberately out of id order).
func domainRows() map[string][]string {
	return map[string][]string{
		"address": {
			nodeElement(1, 20, 10, `{"building":"yes","addr:housenumber":"12",`+
				`"addr:street":"Main Street","addr:street:ru":"Главная улица",`+
				`"addr:city":"Town","addr:city:ru":"Город",`+
				`"name":"House","name:ru":"Дом"}`),
		},
		"way": {
			wayElement(10, `[101,102]`, `[{"lat":1,"lon":1},{"lat":2,"lon":2}]`,
				`{"highway":"primary","ref":"A1","name":"Main Road","name:ru":"Главная дорога",`+
					`"addr:street":"Central Street","addr:street:ru":"Центральная улица",`+
					`"addr:city":"Town","addr:city:ru":"Город","oneway":"yes"}`),
			wayElement(11, `[111,112,113,111]`,
				`[{"lat":1,"lon":1},{"lat":1,"lon":2},{"lat":2,"lon":2},{"lat":1,"lon":1}]`,
				`{"building":"yes","addr:housenumber":"7","addr:street":"Main Street",`+
					`"addr:street:ru":"Главная улица","addr:city":"Town",`+
					`"name":"Building","name:ru":"Здание"}`),
		},
		"geometry": {
			// Both a building and an area: keep both projected records with
			// the same assembled polygon.
			relationElement(20, `{"type":"multipolygon","building":"yes","landuse":"quarry",`+
				`"addr:housenumber":"1","addr:street":"Quarry Road",`+
				`"addr:street:ru":"Карьерная улица","name":"Mixed","name:ru":"Смешанный",`+
				`"addr:city":"Town"}`,
				memberElement("way", 501, "outer"),
				memberElement("way", 502, "inner")),
			relationElement(21, `{"type":"boundary","landuse":"industrial","name":"Factory"}`,
				memberElement("way", 501, "outer")),
			// A boundary building has an address but, like the generator,
			// produces no polygon.
			relationElement(22, `{"type":"boundary","building":"yes","addr:housenumber":"3",`+
				`"addr:street":"Boundary Street","name":"Boundary Building"}`,
				memberElement("way", 501, "outer")),
			// A zone-only row is still yielded with neither pointer set.
			relationElement(23, `{"type":"boundary","admin_level":"4","name":"Region","name:ru":"Регион"}`,
				memberElement("way", 501, "outer")),
			squareWay(501, 1, 1, 1),
			squareWay(502, 1.2, 1.2, 0.6),
		},
		"zone sample": {
			zoneIDElement(30),
			zoneIDElement(31),
		},
		"zone margin": {
			// 31 is discovered twice; the fetch must list it once.
			zoneIDElement(31),
		},
		// Deliberately out of id order: the scan sorts the zones by relation id.
		"zone fetch": {
			relationElement(31, `{"type":"multipolygon","place":"city","name":"City"}`,
				memberElement("way", 602, "outer")),
			relationElement(30, `{"type":"boundary","boundary":"administrative","admin_level":"2",`+
				`"name":"Country","name:ru":"Страна"}`,
				memberElement("way", 601, "outer")),
			squareWay(601, 1, 1, 1),
			squareWay(602, 2, 2, 1),
		},
		"translation": {
			relationElement(41, `{"type":"route","name":"Same","name:ru":"Same"}`),
			relationElement(42, `{"type":"route","route":"bus","name":"Route 1","name:ru":"Маршрут 1"}`),
			relationElement(40, `{"type":"associatedStreet","name":"Main Street","name:ru":"Главная улица"}`),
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

// TestNativeDomainMatchesProjector pins the native Overpass projection to the
// adapter's output: for the same responses and order, every domain stream
// yields identical records.
func TestNativeDomainMatchesProjector(t *testing.T) {
	srv, _ := serveDomainResponses(t, domainRows())
	native := newTestRepository(t, srv.URL, func(c *Config) {
		c.Locale = "ru"
		c.ZoneSampleGrid = 1
	})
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
		if point.Lon != 10 || point.Lat != 20 {
			t.Errorf("coordinates = %v, %v; want 10, 20", point.Lon, point.Lat)
		}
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
		if got[0].ID != 10 || got[1].ID != 11 {
			t.Fatalf("way ids = %d, %d; want 10, 11 in source order", got[0].ID, got[1].ID)
		}

		road := got[0]
		if road.Road == nil || road.Building != nil {
			t.Fatalf("road feature = %+v", road)
		}
		if road.Road.Ref != "A1" || road.Road.Oneway != 1 {
			t.Errorf("road = %+v, want ref A1 and forward oneway", road.Road)
		}
		if road.Road.Name.Localized != "Главная дорога" ||
			road.Road.Street.Localized != "Центральная улица" ||
			road.Road.City.Localized != "Город" {
			t.Errorf("road names = %+v", road.Road)
		}
		if len(road.Road.Nodes) != 2 || !road.Road.Nodes[0].Found || !road.Road.Nodes[1].Found {
			t.Errorf("road nodes = %+v, want the way's coordinates", road.Road.Nodes)
		}

		building := got[1]
		if building.Building == nil || building.Road != nil {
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
		for i, wantID := range []int64{20, 21, 22, 23} {
			if got[i].ID != wantID {
				t.Errorf("relation feature %d id = %d, want %d", i, got[i].ID, wantID)
			}
		}

		mixed := got[0]
		if mixed.Building == nil || mixed.Area == nil {
			t.Fatalf("mixed relation = %+v, want both roles", mixed)
		}
		if mixed.Area.Kind != osmrepo.AreaIndustrial {
			t.Errorf("mixed area kind = %v, want industrial", mixed.Area.Kind)
		}
		if mixed.Building.Polygon == nil || mixed.Area.Polygon == nil {
			t.Errorf("mixed polygons = building %v, area %v; want the assembled geometry",
				mixed.Building.Polygon, mixed.Area.Polygon)
		}
		if !mixed.Building.Polygon.Equal(mixed.Area.Polygon) {
			t.Errorf("mixed polygons differ: building %v, area %v",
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
		if got[0].ID != 30 || got[0].Kind != osmrepo.ZoneCountry ||
			got[0].Names.Localized != "Страна" {
			t.Errorf("country zone = %+v", got[0])
		}
		if got[1].ID != 31 || got[1].Kind != osmrepo.ZonePlace {
			t.Errorf("place zone = %+v", got[1])
		}
	})

	t.Run("translations", func(t *testing.T) {
		got := collectDomain(t, native.IterTranslations())
		want := collectDomain(t, adapted.IterTranslations())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("native translations = %+v, want the adapter's %+v", got, want)
		}
		wantTranslations := []osmrepo.NameTranslation{
			{Official: "Main Street", Localized: "Главная улица"},
			{Official: "Route 1", Localized: "Маршрут 1"},
		}
		if !reflect.DeepEqual(got, wantTranslations) {
			t.Fatalf("translations = %+v, want %+v sorted by relation id", got, wantTranslations)
		}
	})
}

// TestNativeDomainScansRawStreamOnce guards the stream wrapping: one projected
// stream opens exactly the raw stream it projects, never two.
func TestNativeDomainScansRawStreamOnce(t *testing.T) {
	newRepo := func(t *testing.T) (*Repository, *domainScanLog) {
		t.Helper()
		srv, log := serveDomainResponses(t, domainRows())
		repo := newTestRepository(t, srv.URL, func(c *Config) {
			c.Locale = "ru"
			c.ZoneSampleGrid = 1
		})
		return repo, log
	}

	otherStreams := func(t *testing.T, log *domainScanLog, allowed ...string) {
		t.Helper()
		allow := make(map[string]bool, len(allowed))
		for _, kind := range allowed {
			allow[kind] = true
		}
		for _, kind := range []string{"address", "way", "geometry", "zone sample", "zone margin", "zone fetch", "translation", "other"} {
			if allow[kind] {
				continue
			}
			if got := log.get(kind); got != 0 {
				t.Errorf("%s queries = %d, want 0", kind, got)
			}
		}
	}

	t.Run("address points", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterAddressPoints())
		if got := log.get("address"); got != 1 {
			t.Fatalf("address queries = %d, want 1", got)
		}
		otherStreams(t, log, "address")
	})

	t.Run("way features", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterWayFeatures())
		if got := log.get("way"); got != 1 {
			t.Fatalf("way queries = %d, want 1", got)
		}
		otherStreams(t, log, "way")
	})

	t.Run("relation features", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterRelationFeatures())
		if got := log.get("geometry"); got != 1 {
			t.Fatalf("geometry queries = %d, want 1", got)
		}
		otherStreams(t, log, "geometry")
	})

	t.Run("zones", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterZones())
		if log.get("zone sample") != 1 || log.get("zone margin") != 1 || log.get("zone fetch") != 1 {
			t.Fatalf("zone queries = sample %d, margin %d, fetch %d; want 1 each",
				log.get("zone sample"), log.get("zone margin"), log.get("zone fetch"))
		}
		otherStreams(t, log, "zone sample", "zone margin", "zone fetch")
	})

	t.Run("translations", func(t *testing.T) {
		repo, log := newRepo(t)
		collectDomain(t, repo.IterTranslations())
		if got := log.get("translation"); got != 1 {
			t.Fatalf("translation queries = %d, want 1", got)
		}
		otherStreams(t, log, "translation")
	})
}

// TestNativeDomainReusesRawScanCaches pins that the projected relation, zone
// and translation streams share the existing raw scan caches instead of
// reissuing their global queries. Address nodes and ways have no scan cache in
// the raw source, so they are not covered here.
func TestNativeDomainReusesRawScanCaches(t *testing.T) {
	srv, log := serveDomainResponses(t, domainRows())
	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.Locale = "ru"
		c.ZoneSampleGrid = 1
	})

	// A raw call and two projected calls of the same scan issue it once.
	collectDomain(t, repo.IterRelations())
	collectDomain(t, repo.IterRelationFeatures())
	collectDomain(t, repo.IterRelationFeatures())
	if got := log.get("geometry"); got != 1 {
		t.Errorf("geometry queries = %d, want 1", got)
	}

	collectDomain(t, repo.IterZones())
	collectDomain(t, repo.IterZones())
	if log.get("zone sample") != 1 || log.get("zone margin") != 1 || log.get("zone fetch") != 1 {
		t.Errorf("zone queries = sample %d, margin %d, fetch %d; want 1 each",
			log.get("zone sample"), log.get("zone margin"), log.get("zone fetch"))
	}

	collectDomain(t, repo.IterTranslations())
	collectDomain(t, repo.IterTranslations())
	if got := log.get("translation"); got != 1 {
		t.Errorf("translation queries = %d, want 1", got)
	}
}

// TestNativeDomainInterfaces pins the interface split: the same concrete
// repository is both the raw source and its own projected repository.
func TestNativeDomainInterfaces(t *testing.T) {
	srv, _ := serveDomainResponses(t, domainRows())
	repo := newTestRepository(t, srv.URL, nil)

	var raw osmrepo.RawRepository = repo
	var projected osmrepo.Repository = repo
	if any(raw) != any(projected) {
		t.Fatalf("raw %T and projected %T are different repositories", raw, projected)
	}
}
