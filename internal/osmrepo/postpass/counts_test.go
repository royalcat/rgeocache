package postpass

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/royalcat/rgeocache/internal/osmrepo"
)

const countsRowJSON = `{"address_nodes":11,"road_ways":7,"building_ways":5,` +
	`"zone_relations":4,"building_relations":3,"area_relations":2,"translation_relations":0}`

// quietLogger discards warnings so an expected count failure does not spam the
// test output.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestCountsQueryShapeAndValues(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		writePostpass(t, w, testTimestamp, countsRowJSON)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	want := osmrepo.Counts{
		AddressNodes:      11,
		RoadWays:          7,
		BuildingWays:      5,
		ZoneRelations:     4,
		BuildingRelations: 3,
		AreaRelations:     2,
		// Locale is empty, so the translation subquery is a literal zero.
		TranslationRelations: 0,
	}
	if got := repo.Counts(); got != want {
		t.Errorf("Counts = %+v, want %+v", got, want)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(requests))
	}
	data := requests[0].data
	for _, fragment := range []string{
		"SELECT",
		"count(*)",
		"postpass_point",
		"postpass_line",
		"postpass_polygon",
		"planet_osm_ways",
		"ST_MakeEnvelope(-10,-5,10,5,4326)",
		"AS address_nodes",
		"AS road_ways",
		"AS building_ways",
		"AS zone_relations",
		"AS building_relations",
		"AS area_relations",
		"AS translation_relations",
	} {
		if !strings.Contains(data, fragment) {
			t.Errorf("counts query has no %q:\n%s", fragment, data)
		}
	}
	if strings.Contains(data, "planet_osm_rels") {
		t.Errorf("counts query scans translation relations without a locale:\n%s", data)
	}
	if strings.HasSuffix(strings.TrimSpace(data), ";") {
		t.Errorf("counts query ends with a semicolon:\n%s", data)
	}
}

func TestCountsIncludesTranslationsWithLocale(t *testing.T) {
	var mu sync.Mutex
	var data string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		data = req.data
		mu.Unlock()
		writePostpass(t, w, testTimestamp,
			`{"address_nodes":0,"road_ways":0,"building_ways":0,`+
				`"zone_relations":0,"building_relations":0,"area_relations":0,"translation_relations":9}`)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })

	if got := repo.Counts(); got.TranslationRelations != 9 {
		t.Errorf("TranslationRelations = %d, want 9", got.TranslationRelations)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, fragment := range []string{
		"planet_osm_rels",
		`tags->>'type' IN ('associatedStreet','route')`,
		`tags ? 'name'`,
		`tags ? 'name:ru'`,
	} {
		if !strings.Contains(data, fragment) {
			t.Errorf("counts query has no %q:\n%s", fragment, data)
		}
	}
}

func TestCountsAreCached(t *testing.T) {
	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		requests++
		mu.Unlock()
		writePostpass(t, w, testTimestamp, countsRowJSON)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	first := repo.Counts()
	second := repo.Counts()
	if first != second {
		t.Errorf("Counts changed between calls: %+v then %+v", first, second)
	}

	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("got %d requests, want 1 (the result is cached)", requests)
	}
}

func TestCountsErrorIsZeroAndCached(t *testing.T) {
	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "count query is too expensive")
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = quietLogger() })

	if got := repo.Counts(); got != (osmrepo.Counts{}) {
		t.Errorf("Counts after an error = %+v, want zero", got)
	}
	// A second call must return the cached zero without another request.
	if got := repo.Counts(); got != (osmrepo.Counts{}) {
		t.Errorf("Counts after an error = %+v, want zero", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("got %d requests, want 1 (the failure is cached too)", requests)
	}
}

func TestCountsMalformedRowIsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		// A result row must be an object; a scalar cannot be decoded.
		writePostpass(t, w, testTimestamp, `5`)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = quietLogger() })

	if got := repo.Counts(); got != (osmrepo.Counts{}) {
		t.Errorf("Counts = %+v, want zero after a malformed count row", got)
	}
}
