package overpass

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

const (
	wantRelationsQuery = `[out:json][timeout:180];` +
		`(rel["type"~"^(boundary|multipolygon)$"]["building"]["addr:housenumber"]["addr:street"](-5,-10,5,10);` +
		`rel["type"~"^(boundary|multipolygon)$"]["landuse"~"^(quarry|industrial)$"](-5,-10,5,10);` +
		`rel["type"~"^(boundary|multipolygon)$"]["boundary"="protected_area"](-5,-10,5,10););` +
		`out body;way(r);out body geom asc;`

	wantTranslationsQuery = `[out:json][timeout:180];` +
		`rel["type"~"^(associatedStreet|route)$"]["name"]["name:ru"];out tags;`
)

// relationElement renders one Overpass relation element.
func relationElement(id int64, tags string, members ...string) string {
	return fmt.Sprintf(`{"type":"relation","id":%d,"members":[%s],"tags":%s}`,
		id, strings.Join(members, ","), tags)
}

// memberElement renders one Overpass relation member.
func memberElement(typ string, ref int64, role string) string {
	return fmt.Sprintf(`{"type":%q,"ref":%d,"role":%q}`, typ, ref, role)
}

// squareWay renders a closed square member way with a closed geometry ring.
// Its node ids are derived from the way id so they stay unique.
func squareWay(id int64, lat, lon, size float64) string {
	n := id * 10
	nodes := fmt.Sprintf(`[%d,%d,%d,%d,%d]`, n+1, n+2, n+3, n+4, n+1)
	geometry := fmt.Sprintf(
		`[{"lat":%v,"lon":%v},{"lat":%v,"lon":%v},{"lat":%v,"lon":%v},{"lat":%v,"lon":%v},{"lat":%v,"lon":%v}]`,
		lat, lon,
		lat, lon+size,
		lat+size, lon+size,
		lat+size, lon,
		lat, lon,
	)
	return wayElement(id, nodes, geometry, `{}`)
}

func collectRelations(t *testing.T, repo *Repository) ([]classifiedRelation, error) {
	t.Helper()
	var relations []classifiedRelation
	for rel, err := range repo.iterRelations() {
		if err != nil {
			return relations, err
		}
		relations = append(relations, rel)
	}
	return relations, nil
}

func collectTranslations(t *testing.T, repo *Repository) ([]osmrepo.NameTranslation, error) {
	t.Helper()
	var translations []osmrepo.NameTranslation
	for translation, err := range repo.IterTranslations() {
		if err != nil {
			return translations, err
		}
		translations = append(translations, translation)
	}
	return translations, nil
}

func relationIDs(relations []classifiedRelation) []osm.RelationID {
	ids := make([]osm.RelationID, len(relations))
	for i, rel := range relations {
		ids[i] = rel.Object.ID
	}
	return ids
}

func equalRelationIDs(a, b []osm.RelationID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRelationsGeometryRequestAndDecoding(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()

		if !strings.Contains(req.data, "way(r)") {
			t.Errorf("unexpected query: %s", req.data)
			writeOverpass(t, w, testTimestamp)
			return
		}
		writeOverpass(t, w, testTimestamp,
			relationElement(500,
				`{"type":"multipolygon","building":"yes","addr:housenumber":"10","addr:street":"Main Street","name":"House"}`,
				memberElement("way", 501, "outer"),
				memberElement("way", 502, "inner"),
				memberElement("node", 9, "label"),
				memberElement("relation", 8, "subarea"),
			),
			relationElement(550,
				`{"type":"multipolygon","building":"yes","addr:housenumber":"3","addr:street":"A","boundary":"protected_area","name":"Mixed"}`,
				memberElement("way", 501, "outer"),
			),
			squareWay(501, 1, 1, 1),
			squareWay(502, 1.2, 1.2, 0.6),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if got, want := relationIDs(relations), []osm.RelationID{500, 550}; !equalRelationIDs(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}

	mu.Lock()
	if len(requests) != 1 {
		t.Errorf("got %d requests, want the geometry query", len(requests))
	} else if requests[0].data != wantRelationsQuery {
		t.Errorf("query =\n%s\nwant\n%s", requests[0].data, wantRelationsQuery)
	}
	mu.Unlock()

	buildingRel := relations[0]
	if want := osmrepo.RelationKinds(osmrepo.RelationBuilding); buildingRel.Kinds != want {
		t.Errorf("relation 500 kinds = %v, want %v", buildingRel.Kinds, want)
	}
	if !buildingRel.Object.Visible {
		t.Error("relation 500 is not visible")
	}
	if got := buildingRel.Object.Tags.Find("type"); got != "multipolygon" {
		t.Errorf("relation 500 type tag = %q, want multipolygon", got)
	}
	wantMembers := osm.Members{
		{Type: osm.TypeWay, Ref: 501, Role: "outer"},
		{Type: osm.TypeWay, Ref: 502, Role: "inner"},
		{Type: osm.TypeNode, Ref: 9, Role: "label"},
		{Type: osm.TypeRelation, Ref: 8, Role: "subarea"},
	}
	if len(buildingRel.Object.Members) != len(wantMembers) {
		t.Fatalf("relation 500 has %d members, want %d", len(buildingRel.Object.Members), len(wantMembers))
	}
	for i, want := range wantMembers {
		if got := buildingRel.Object.Members[i]; got.Type != want.Type || got.Ref != want.Ref || got.Role != want.Role {
			t.Errorf("relation 500 member %d = %+v, want %+v", i, got, want)
		}
	}

	poly, err := repo.relationPolygon(buildingRel.Object)
	if err != nil {
		t.Fatalf("relationPolygon(500): %v", err)
	}
	if len(poly) != 1 || len(poly[0]) != 2 {
		t.Fatalf("relation 500 polygon = %d polygons with %d rings, want 1 with 2", len(poly), len(poly[0]))
	}
	outer := poly[0][0]
	if !outer.Closed() || len(outer) != 5 {
		t.Errorf("relation 500 outer ring is not a closed 5-point ring: %v", outer)
	}
	wantBound := orb.Bound{Min: orb.Point{1, 1}, Max: orb.Point{2, 2}}
	if got := outer.Bound(); got != wantBound {
		t.Errorf("relation 500 outer bound = %v, want %v", got, wantBound)
	}
	inner := poly[0][1]
	if !inner.Closed() || len(inner) != 5 {
		t.Errorf("relation 500 inner ring is not a closed 5-point ring: %v", inner)
	}

	// relationPolygon hands out copies: the generator simplifies some
	// polygons in place, and the scan replays the same geometry on the second
	// IterRelations call.
	outer[0] = orb.Point{-100, -100}
	again, err := repo.relationPolygon(buildingRel.Object)
	if err != nil {
		t.Fatalf("second relationPolygon(500): %v", err)
	}
	if got := again[0][0][0]; got != (orb.Point{1, 1}) {
		t.Errorf("stored polygon changed to %v after mutating the returned copy", got)
	}

	mixed := relations[1]
	wantKinds := osmrepo.RelationKinds(osmrepo.RelationBuilding | osmrepo.RelationArea)
	if mixed.Kinds != wantKinds {
		t.Errorf("relation 550 kinds = %v, want %v", mixed.Kinds, wantKinds)
	}
	mixedPoly, err := repo.relationPolygon(mixed.Object)
	if err != nil {
		t.Fatalf("relationPolygon(550): %v", err)
	}
	if len(mixedPoly) != 1 || len(mixedPoly[0]) != 1 {
		t.Fatalf("relation 550 polygon = %d polygons with %d rings, want 1 with 1", len(mixedPoly), len(mixedPoly[0]))
	}
	if !mixedPoly[0][0].Closed() {
		t.Errorf("relation 550 outer ring is not closed: %v", mixedPoly[0][0])
	}

	for _, rel := range []*osm.Relation{nil, {ID: 551}} {
		poly, err := repo.relationPolygon(rel)
		if !errors.Is(err, osmrepo.ErrNotFound) || poly != nil {
			t.Errorf("relationPolygon(unknown) = %v, %v; want nil, ErrNotFound", poly, err)
		}
	}
}

func TestRelationTranslations(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()

		if strings.Contains(req.data, "out tags") {
			writeOverpass(t, w, testTimestamp,
				// Out of id order on purpose: the stream is sorted by relation
				// id, not by response order.
				relationElement(701,
					`{"type":"route","route":"bus","name":"Route 1","name:ru":"Маршрут 1"}`),
				relationElement(700,
					`{"type":"associatedStreet","name":"Main Street","name:ru":"Главная улица"}`),
				// A response element of another type is ignored.
				`{"type":"way","id":1,"tags":{}}`,
				// A relation without a usable pair is dropped.
				relationElement(702, `{"type":"route","name":"Same","name:ru":"Same"}`),
			)
			return
		}
		t.Errorf("unexpected query: %s", req.data)
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })

	translations, err := collectTranslations(t, repo)
	if err != nil {
		t.Fatalf("IterTranslations: %v", err)
	}
	want := []osmrepo.NameTranslation{
		{Official: "Main Street", Localized: "Главная улица"},
		{Official: "Route 1", Localized: "Маршрут 1"},
	}
	if len(translations) != len(want) {
		t.Fatalf("translations = %+v, want %+v (sorted by relation id)", translations, want)
	}
	for i := range want {
		if translations[i] != want[i] {
			t.Errorf("translation %d = %+v, want %+v", i, translations[i], want[i])
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want only the translation query", len(requests))
	}
	if requests[0].data != wantTranslationsQuery {
		t.Errorf("translation query =\n%s\nwant\n%s", requests[0].data, wantTranslationsQuery)
	}
}

func TestRelationTranslationsSkippedWithoutLocale(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		if strings.Contains(req.data, "out tags") {
			t.Errorf("translation query issued without a locale: %s", req.data)
		}
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	translations, err := collectTranslations(t, repo)
	if err != nil {
		t.Fatalf("IterTranslations: %v", err)
	}
	if len(translations) != 0 {
		t.Errorf("got %d translations, want none", len(translations))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 0 {
		t.Fatalf("got %d requests, want none without a locale", len(requests))
	}
}

func TestRelationScanIsCached(t *testing.T) {
	var mu sync.Mutex
	geometryCalls, zoneCalls, translationCalls := 0, 0, 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		switch {
		case strings.Contains(req.data, "out tags"):
			translationCalls++
		case strings.Contains(req.data, "out ids"):
			zoneCalls++
		default:
			geometryCalls++
		}
		mu.Unlock()

		if strings.Contains(req.data, "out tags") {
			writeOverpass(t, w, testTimestamp,
				relationElement(700, `{"type":"route","name":"Route 1","name:ru":"Маршрут 1"}`))
			return
		}
		writeOverpass(t, w, testTimestamp,
			relationElement(500,
				`{"type":"multipolygon","building":"yes","addr:housenumber":"10","addr:street":"Main Street"}`,
				memberElement("way", 501, "outer")),
			squareWay(501, 1, 1, 1),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })

	first, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("first IterRelations: %v", err)
	}
	second, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("second IterRelations: %v", err)
	}
	if got, want := relationIDs(second), relationIDs(first); !equalRelationIDs(got, want) {
		t.Errorf("second scan ids = %v, want the first scan ids %v", got, want)
	}
	if len(first) != 1 {
		t.Fatalf("got %d relations, want the geometry relation only", len(first))
	}
	if _, err := repo.relationPolygon(first[0].Object); err != nil {
		t.Errorf("relationPolygon after the second call: %v", err)
	}

	translationsFirst, err := collectTranslations(t, repo)
	if err != nil {
		t.Fatalf("first IterTranslations: %v", err)
	}
	translationsSecond, err := collectTranslations(t, repo)
	if err != nil {
		t.Fatalf("second IterTranslations: %v", err)
	}
	if len(translationsFirst) != 1 || len(translationsSecond) != 1 ||
		translationsFirst[0] != translationsSecond[0] {
		t.Errorf("translation scans = %+v and %+v, want the same single pair",
			translationsFirst, translationsSecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if geometryCalls != 1 || translationCalls != 1 || zoneCalls != 0 {
		t.Errorf("got %d geometry, %d translation and %d zone requests, want one geometry and one translation, no zone",
			geometryCalls, translationCalls, zoneCalls)
	}
}

func TestRelationsQueryOptions(t *testing.T) {
	var mu sync.Mutex
	var data []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		data = append(data, req.data)
		mu.Unlock()
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.Locale = "ru"
		c.QueryTimeout = 90 * time.Second
		c.MaxSize = 1048576
	})
	if _, err := collectRelations(t, repo); err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if _, err := collectTranslations(t, repo); err != nil {
		t.Fatalf("IterTranslations: %v", err)
	}

	optionsPrefix := "[out:json][timeout:90][maxsize:1048576];"
	wantGeometry := strings.Replace(wantRelationsQuery,
		"[out:json][timeout:180];", optionsPrefix, 1)
	wantTranslation := strings.Replace(wantTranslationsQuery,
		"[out:json][timeout:180];", optionsPrefix, 1)

	mu.Lock()
	defer mu.Unlock()
	if len(data) != 2 {
		t.Fatalf("got %d requests, want 2", len(data))
	}
	want := []string{wantGeometry, wantTranslation}
	for i := range want {
		if data[i] != want[i] {
			t.Errorf("request %d =\n%s\nwant\n%s", i, data[i], want[i])
		}
	}
}

func TestRelationWithoutUsableGeometryIsSkipped(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturePost(t, r)
		writeOverpass(t, w, testTimestamp,
			// The member way is not in the response: the relation cannot be
			// assembled and is skipped.
			relationElement(800,
				`{"type":"multipolygon","building":"yes","addr:housenumber":"1","addr:street":"A"}`,
				memberElement("way", 999, "outer")),
			// No outer or inner ways at all.
			relationElement(801,
				`{"type":"multipolygon","building":"yes","addr:housenumber":"2","addr:street":"A"}`,
				memberElement("node", 9, "label")),
			// Usable: yields and keeps the scan going.
			relationElement(802,
				`{"type":"multipolygon","building":"yes","addr:housenumber":"3","addr:street":"A"}`,
				memberElement("way", 501, "outer")),
			// No members at all.
			relationElement(803,
				`{"type":"multipolygon","landuse":"industrial","name":"Empty"}`),
			squareWay(501, 1, 1, 1),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = logger })

	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if got, want := relationIDs(relations), []osm.RelationID{802}; !equalRelationIDs(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}
	if poly, err := repo.relationPolygon(relations[0].Object); err != nil || len(poly) != 1 {
		t.Errorf("relationPolygon(802) = %v, %v; want a polygon", poly, err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "missing member way") {
		t.Errorf("missing missing-member-way warning:\n%s", logs)
	}
	if !strings.Contains(logs, "without outer or inner ways") {
		t.Errorf("missing no-ring-ways warning:\n%s", logs)
	}
}

func TestRelationTimestampChangeBetweenQueries(t *testing.T) {
	const otherTimestamp = "2026-02-03T04:05:06Z"

	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests++
		mu.Unlock()

		if strings.Contains(req.data, "out tags") {
			writeOverpass(t, w, otherTimestamp,
				relationElement(700, `{"type":"route","name":"Route 1","name:ru":"Маршрут 1"}`))
			return
		}
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })

	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if len(relations) != 0 {
		t.Errorf("got %d relations, want none", len(relations))
	}

	translations, err := collectTranslations(t, repo)
	if err == nil {
		t.Fatal("expected a timestamp change error")
	}
	if len(translations) != 0 {
		t.Errorf("got %d translations, want none before the error", len(translations))
	}
	if !strings.Contains(err.Error(), "timestamp changed") {
		t.Errorf("error = %v, want a timestamp change error", err)
	}

	// The failed scan is cached: the second call replays the error without
	// reissuing the queries.
	if _, err := collectTranslations(t, repo); err == nil || !strings.Contains(err.Error(), "timestamp changed") {
		t.Errorf("second IterTranslations error = %v, want the cached timestamp change error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 2 {
		t.Errorf("got %d requests, want 2 (the cached scan reissues nothing)", requests)
	}
}

func TestRelationScanErrorIsCached(t *testing.T) {
	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w,
			`{"osm3s":{"timestamp_osm_base":%q},"remark":"runtime error: Query timed out","elements":[]}`,
			testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	for i := 0; i < 2; i++ {
		if _, err := collectRelations(t, repo); err == nil {
			t.Fatalf("call %d: expected an error", i+1)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("got %d requests, want 1 (the error is cached)", requests)
	}
}

func TestLocaleValidation(t *testing.T) {
	for _, locale := range []string{"", "ru", "be", "zh-Hans", "sr_Latn", "en"} {
		cfg := Config{URL: "http://example.com/interpreter", BBox: testBBox(), Locale: locale}
		repo, err := New(cfg)
		if err != nil {
			t.Errorf("locale %q: New: %v", locale, err)
			continue
		}
		if repo.locale != locale {
			t.Errorf("locale %q: stored %q", locale, repo.locale)
		}
		_ = repo.Close()
	}
	for _, locale := range []string{"ru ru", "ru;out", "ru:foo", "ru/../x", `ru"]`} {
		cfg := Config{URL: "http://example.com/interpreter", BBox: testBBox(), Locale: locale}
		if _, err := New(cfg); err == nil {
			t.Errorf("locale %q: New succeeded, want a validation error", locale)
		}
	}
}
