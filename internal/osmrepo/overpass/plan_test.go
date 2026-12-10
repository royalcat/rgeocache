package overpass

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

var qlBBoxPattern = regexp.MustCompile(
	`\((-?[0-9.eE+]+),(-?[0-9.eE+]+),(-?[0-9.eE+]+),(-?[0-9.eE+]+)\)`)

// qlBBoxFromQuery extracts the bbox a count query was built for. A query can
// repeat the same bbox for a union selector.
func qlBBoxFromQuery(data string) (orb.Bound, error) {
	matches := qlBBoxPattern.FindAllStringSubmatch(data, -1)
	if len(matches) == 0 {
		return orb.Bound{}, fmt.Errorf("no bbox in %q", data)
	}
	var bounds [4]float64
	for i, match := range matches {
		var values [4]float64
		for j := range values {
			v, err := strconv.ParseFloat(match[j+1], 64)
			if err != nil {
				return orb.Bound{}, fmt.Errorf("parse bbox coordinate %q: %w", match[j+1], err)
			}
			values[j] = v
		}
		if i == 0 {
			bounds = values
			continue
		}
		if values != bounds {
			return orb.Bound{}, fmt.Errorf("query carries different bboxes: %v and %v", bounds, values)
		}
	}
	// Overpass QL order is south,west,north,east.
	return orb.Bound{
		Min: orb.Point{bounds[1], bounds[0]},
		Max: orb.Point{bounds[3], bounds[2]},
	}, nil
}

// planCountResponse answers a count query for b: the root carries a workload
// over the limit, a quadrant a tiny one.
func planCountResponse(t *testing.T, data string, b, root orb.Bound) string {
	t.Helper()
	rooted := b == root
	switch {
	case strings.Contains(data, "node["):
		if rooted {
			return countElementJSON(100, 0, 0)
		}
		return countElementJSON(2, 0, 0)
	case strings.Contains(data, `way["highway"`):
		if rooted {
			return countElementJSON(0, 1, 0)
		}
		return countElementJSON(0, 0, 0)
	case strings.Contains(data, `way["building"]`):
		if rooted {
			return countElementJSON(0, 1, 0)
		}
		return countElementJSON(0, 0, 0)
	case strings.Contains(data, `rel["type"~"^(boundary|multipolygon)$"]["building"]`):
		if rooted {
			return countElementJSON(0, 0, 1)
		}
		return countElementJSON(0, 0, 0)
	case strings.Contains(data, "landuse"):
		if rooted {
			return countElementJSON(0, 0, 1)
		}
		return countElementJSON(0, 0, 0)
	default:
		t.Errorf("unexpected count query:\n%s", data)
		return countElementJSON(0, 0, 0)
	}
}

func TestPlanTilesSplitsAndCaches(t *testing.T) {
	root := testBBox()
	var mu sync.Mutex
	queries := make(map[string]int)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		b, err := qlBBoxFromQuery(req.data)
		if err != nil {
			t.Errorf("%v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		queries[fmt.Sprint(b)]++
		mu.Unlock()
		writeOverpass(t, w, testTimestamp, planCountResponse(t, req.data, b, root))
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
		if tile.Counts.AddressNodes != 2 || tile.Counts.Work() != 2 {
			t.Errorf("tile %v counts = %+v, want the quadrant counts", tile.BBox, tile.Counts)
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
		// Five streams per bbox, no translations without a locale.
		if count != 5 {
			t.Errorf("bbox %s counted %d times, want 5 stream queries", key, count)
		}
	}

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

func TestPlanTilesReturnsStreamError(t *testing.T) {
	root := testBBox()
	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		b, err := qlBBoxFromQuery(req.data)
		mu.Lock()
		requests++
		mu.Unlock()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if b != root && strings.Contains(req.data, `way["highway"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "runtime error: query timed out")
			return
		}
		writeOverpass(t, w, testTimestamp, planCountResponse(t, req.data, b, root))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = quietLogger() })
	_, err := repo.PlanTiles(osmrepo.TileOptions{MaxElements: 10})
	if err == nil || !strings.Contains(err.Error(), "road ways") ||
		!strings.Contains(err.Error(), "[-10,-5,0,0]") {
		t.Fatalf("PlanTiles error = %v, want the failed road stream of the first quadrant", err)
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
}

func TestPlanTilesInvalidOptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request for invalid options")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)
	if _, err := repo.PlanTiles(osmrepo.TileOptions{MaxElements: -1}); err == nil {
		t.Fatal("PlanTiles with a negative MaxElements succeeded, want an error")
	}
}
