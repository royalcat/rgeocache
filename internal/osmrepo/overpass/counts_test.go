package overpass

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// countElementJSON renders one out count element. totals are reported as
// strings, matching the Overpass JSON encoding.
func countElementJSON(nodes, ways, relations int64) string {
	total := nodes + ways + relations
	return fmt.Sprintf(
		`{"type":"count","id":0,"tags":{"nodes":"%d","ways":"%d","relations":"%d","areas":"0","total":"%d"}}`,
		nodes, ways, relations, total)
}

// quietLogger discards warnings so an expected count failure does not spam the
// test output.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// countResponse answers a count query with the totals of its stream.
func countResponse(t *testing.T, data string) string {
	t.Helper()
	switch {
	case strings.Contains(data, "node["):
		return countElementJSON(11, 0, 0)
	case strings.Contains(data, `way["highway"`):
		return countElementJSON(0, 7, 0)
	case strings.Contains(data, `way["building"]`):
		return countElementJSON(0, 5, 0)
	case strings.Contains(data, `rel["type"~"^(boundary|multipolygon)$"]["building"]`):
		return countElementJSON(0, 0, 3)
	case strings.Contains(data, "landuse"):
		return countElementJSON(0, 0, 2)
	case strings.Contains(data, "associatedStreet"):
		return countElementJSON(0, 0, 9)
	default:
		t.Errorf("unexpected count query:\n%s", data)
		return countElementJSON(0, 0, 0)
	}
}

func TestCountsQueriesAndMapping(t *testing.T) {
	var mu sync.Mutex
	var queries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		queries = append(queries, req.data)
		mu.Unlock()
		writeOverpass(t, w, testTimestamp, countResponse(t, req.data))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })

	want := osmrepo.Counts{
		AddressNodes: 11,
		RoadWays:     7,
		BuildingWays: 5,
		// Zone discovery is is_in sampling, so no cheap zone count exists.
		ZoneRelations:        0,
		BuildingRelations:    3,
		AreaRelations:        2,
		TranslationRelations: 9,
	}
	if got := repo.Counts(); got != want {
		t.Errorf("Counts = %+v, want %+v", got, want)
	}
	// Counts asks for one request set per repository; a second call replays it.
	if got := repo.Counts(); got != want {
		t.Errorf("Counts after caching = %+v, want %+v", got, want)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 6 {
		t.Fatalf("got %d count queries, want 6", len(queries))
	}

	wantQueries := []string{
		`[out:json][timeout:180];node["addr:housenumber"]["addr:street"]["building"](-5,-10,5,10);out count;`,
		`[out:json][timeout:180];way["highway"~"^(motorway|trunk|primary|secondary|tertiary|residential|unclassified)$"](-5,-10,5,10);out count;`,
		`[out:json][timeout:180];way["building"]["addr:housenumber"]["addr:street"](-5,-10,5,10);out count;`,
		`[out:json][timeout:180];rel["type"~"^(boundary|multipolygon)$"]["building"]["addr:housenumber"]["addr:street"](-5,-10,5,10);out count;`,
		`[out:json][timeout:180];(rel["type"~"^(boundary|multipolygon)$"]["landuse"~"^(quarry|industrial)$"](-5,-10,5,10);rel["type"~"^(boundary|multipolygon)$"]["boundary"="protected_area"](-5,-10,5,10););out count;`,
		`[out:json][timeout:180];rel["type"~"^(associatedStreet|route)$"]["name"]["name:ru"];out count;`,
	}
	for _, want := range wantQueries {
		found := false
		for _, got := range queries {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing count query:\n%s\ngot:\n%s", want, strings.Join(queries, "\n"))
		}
	}
	for _, got := range queries {
		if !strings.Contains(got, "out count;") {
			t.Errorf("count query has no out count statement:\n%s", got)
		}
	}
}

func TestCountsRetriesOverpassErrorPage(t *testing.T) {
	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests++
		attempt := requests
		mu.Unlock()
		if attempt == 1 {
			// Overpass reports runtime errors as an HTML page with status 200.
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w,
				`<?xml version="1.0"?><html><body><p><strong style="color:#FF0000">Error</strong>: runtime error: Query timed out</p></body></html>`)
			return
		}
		writeOverpass(t, w, testTimestamp, countResponse(t, req.data))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 1
		c.RetryDelay = time.Millisecond
	})

	want := osmrepo.Counts{
		AddressNodes:      11,
		RoadWays:          7,
		BuildingWays:      5,
		BuildingRelations: 3,
		AreaRelations:     2,
	}
	if got := repo.Counts(); got != want {
		t.Errorf("Counts = %+v, want %+v", got, want)
	}

	mu.Lock()
	defer mu.Unlock()
	// First address count fails and is retried; the other four streams follow.
	if requests != 6 {
		t.Errorf("requests = %d, want 6 (one retry plus five count queries)", requests)
	}
}

func TestCountsWithoutLocaleSkipsTranslations(t *testing.T) {
	var mu sync.Mutex
	var queries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		queries = append(queries, req.data)
		mu.Unlock()
		writeOverpass(t, w, testTimestamp, countResponse(t, req.data))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	counts := repo.Counts()
	if counts.TranslationRelations != 0 {
		t.Errorf("TranslationRelations = %d, want 0 without a locale", counts.TranslationRelations)
	}
	if counts.AddressNodes != 11 || counts.RoadWays != 7 || counts.BuildingWays != 5 ||
		counts.BuildingRelations != 3 || counts.AreaRelations != 2 {
		t.Errorf("Counts = %+v, want the non-translation streams populated", counts)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 5 {
		t.Errorf("got %d count queries, want 5 (no translation query)", len(queries))
	}
	for _, data := range queries {
		if strings.Contains(data, "associatedStreet") {
			t.Errorf("translation count query issued without a locale:\n%s", data)
		}
	}
}

func TestCountsFailureKeepsOtherStreams(t *testing.T) {
	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests++
		mu.Unlock()
		if strings.Contains(req.data, `way["highway"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "runtime error: query timed out")
			return
		}
		writeOverpass(t, w, testTimestamp, countResponse(t, req.data))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.Locale = "ru"
		c.Logger = quietLogger()
	})

	counts := repo.Counts()
	if counts.RoadWays != 0 {
		t.Errorf("RoadWays = %d, want 0 for the failed stream", counts.RoadWays)
	}
	if counts.AddressNodes != 11 || counts.BuildingWays != 5 ||
		counts.BuildingRelations != 3 || counts.AreaRelations != 2 || counts.TranslationRelations != 9 {
		t.Errorf("Counts = %+v, want the other streams populated", counts)
	}

	// Call again: the cached partial result must not reissue any query.
	if got := repo.Counts(); got != counts {
		t.Errorf("cached Counts = %+v, want %+v", got, counts)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 6 {
		t.Errorf("got %d requests, want 6 (one query set, cached)", requests)
	}
}

func TestCountsAllErrorsAreZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "bad request")
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = quietLogger() })

	if got := repo.Counts(); got != (osmrepo.Counts{}) {
		t.Errorf("Counts after errors = %+v, want zero", got)
	}
}

func TestDecodeCount(t *testing.T) {
	numbers, err := decodeCount([]json.RawMessage{
		json.RawMessage(`{"type":"node","id":1}`),
		json.RawMessage(countElementJSON(5, 3, 2)),
	})
	if err != nil {
		t.Fatalf("decodeCount: %v", err)
	}
	if numbers.Nodes != 5 || numbers.Ways != 3 || numbers.Relations != 2 || numbers.Total != 10 {
		t.Errorf("decodeCount = %+v, want nodes 5, ways 3, relations 2, total 10", numbers)
	}

	if _, err := decodeCount(nil); err == nil {
		t.Error("decodeCount(nil) succeeded, want an error")
	}
	if _, err := decodeCount([]json.RawMessage{
		json.RawMessage(`{"type":"count","id":0,"tags":{"nodes":"many"}}`),
	}); err == nil {
		t.Error("decodeCount with a non-numeric tag succeeded, want an error")
	}
}
