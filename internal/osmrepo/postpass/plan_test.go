package postpass

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

var envelopePattern = regexp.MustCompile(
	`ST_MakeEnvelope\(([-0-9.eE+]+),([-0-9.eE+]+),([-0-9.eE+]+),([-0-9.eE+]+),4326\)`)

// envelopeFromSQL extracts the tile bbox a counts query was built for.
func envelopeFromSQL(t *testing.T, data string) (orb.Bound, error) {
	t.Helper()
	match := envelopePattern.FindStringSubmatch(data)
	if match == nil {
		return orb.Bound{}, fmt.Errorf("no ST_MakeEnvelope in %q", data)
	}
	values := make([]float64, 4)
	for i := range values {
		v, err := strconv.ParseFloat(match[i+1], 64)
		if err != nil {
			return orb.Bound{}, fmt.Errorf("parse envelope coordinate %q: %w", match[i+1], err)
		}
		values[i] = v
	}
	return orb.Bound{
		Min: orb.Point{values[0], values[1]},
		Max: orb.Point{values[2], values[3]},
	}, nil
}

// tileCountsJSON renders a counts row for a tile.
func tileCountsJSON(addressNodes, roadWays, buildingWays, zoneRelations, buildingRelations, areaRelations int64) string {
	return fmt.Sprintf(
		`{"address_nodes":%d,"road_ways":%d,"building_ways":%d,"zone_relations":%d,`+
			`"building_relations":%d,"area_relations":%d,"translation_relations":0}`,
		addressNodes, roadWays, buildingWays, zoneRelations, buildingRelations, areaRelations)
}

func TestPlanTilesSplitsAndCaches(t *testing.T) {
	root := testBBox()
	const (
		rootRow = `{"address_nodes":100,"road_ways":1,"building_ways":1,"zone_relations":7,` +
			`"building_relations":1,"area_relations":1,"translation_relations":0}`
		childRow = `{"address_nodes":2,"road_ways":0,"building_ways":0,"zone_relations":7,` +
			`"building_relations":0,"area_relations":0,"translation_relations":0}`
	)

	var mu sync.Mutex
	queries := make(map[string]int)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		b, err := envelopeFromSQL(t, req.data)
		if err != nil {
			t.Errorf("%v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		queries[fmt.Sprint(b)]++
		mu.Unlock()
		row := childRow
		if b == root {
			row = rootRow
		}
		writePostpass(t, w, testTimestamp, row)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	opts := osmrepo.TileOptions{MaxElements: 10}
	tiles, err := repo.PlanTiles(opts)
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	if len(tiles) != 4 {
		t.Fatalf("got %d tiles, want 4: %+v", len(tiles), tiles)
	}
	for _, tile := range tiles {
		if tile.Counts.AddressNodes != 2 {
			t.Errorf("tile %v counts = %+v, want the quadrant row", tile.BBox, tile.Counts)
		}
		// Zones are counted but excluded from Work; they must not have
		// caused another split.
		if tile.Counts.ZoneRelations != 7 {
			t.Errorf("tile %v ZoneRelations = %d, want 7", tile.BBox, tile.Counts.ZoneRelations)
		}
	}

	mu.Lock()
	first := make(map[string]int, len(queries))
	for key, count := range queries {
		first[key] = count
	}
	mu.Unlock()
	if len(first) != 5 {
		t.Fatalf("counted %d distinct bboxes, want 5 (root and four quadrants): %v", len(first), first)
	}
	for key, count := range first {
		if count != 1 {
			t.Errorf("bbox %s counted %d times, want 1", key, count)
		}
	}

	// A second plan must reuse both the root once-cache and the per-tile cache.
	again, err := repo.PlanTiles(opts)
	if err != nil {
		t.Fatalf("second PlanTiles: %v", err)
	}
	if !reflect.DeepEqual(tiles, again) {
		t.Errorf("second plan differs: %+v then %+v", tiles, again)
	}
	mu.Lock()
	defer mu.Unlock()
	for key, count := range queries {
		if count != first[key] {
			t.Errorf("bbox %s queried %d times after a second plan, want %d", key, count, first[key])
		}
	}
}

func TestPlanTilesCountError(t *testing.T) {
	t.Run("root", func(t *testing.T) {
		var requests int
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = capturePost(t, r)
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "not today")
		}))
		defer srv.Close()

		repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = quietLogger() })
		if _, err := repo.PlanTiles(osmrepo.TileOptions{MaxElements: 10}); err == nil ||
			!strings.Contains(err.Error(), "tile planner: count") {
			t.Fatalf("PlanTiles error = %v, want a tile count error", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if requests != 1 {
			t.Errorf("requests = %d, want 1", requests)
		}
	})

	t.Run("quadrant", func(t *testing.T) {
		root := testBBox()
		var mu sync.Mutex
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := capturePost(t, r)
			b, err := envelopeFromSQL(t, req.data)
			mu.Lock()
			requests++
			mu.Unlock()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if b != root {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, "too expensive")
				return
			}
			writePostpass(t, w, testTimestamp, tileCountsJSON(100, 1, 1, 0, 1, 1))
		}))
		defer srv.Close()

		repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = quietLogger() })
		_, err := repo.PlanTiles(osmrepo.TileOptions{MaxElements: 10})
		if err == nil || !strings.Contains(err.Error(), "[-10,-5,0,0]") {
			t.Fatalf("PlanTiles error = %v, want the failing quadrant bbox", err)
		}

		// The root once-cache and the failed quadrant are both cached.
		mu.Lock()
		before := requests
		mu.Unlock()
		if _, err := repo.PlanTiles(osmrepo.TileOptions{MaxElements: 10}); err == nil {
			t.Fatal("second PlanTiles succeeded, want the cached error")
		}
		mu.Lock()
		defer mu.Unlock()
		if requests != before {
			t.Errorf("requests after a second failed plan = %d, want %d", requests, before)
		}
	})

	t.Run("invalid options", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request for invalid options")
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		repo := newTestRepository(t, srv.URL, nil)
		if _, err := repo.PlanTiles(osmrepo.TileOptions{}); err == nil {
			t.Fatal("PlanTiles with MaxElements 0 succeeded, want an error")
		}
	})
}
