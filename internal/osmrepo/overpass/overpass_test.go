package overpass

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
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

const testTimestamp = "2026-01-02T03:04:05Z"

const (
	wantAddressQuery = `[out:json][timeout:180];node["addr:housenumber"]["addr:street"]["building"](-5,-10,5,10);out body;`
	wantWaysQuery    = `[out:json][timeout:180];(way["highway"~"^(motorway|trunk|primary|secondary|tertiary|residential|unclassified)$"](-5,-10,5,10);way["building"]["addr:housenumber"]["addr:street"](-5,-10,5,10););out body geom asc;`
)

func testBBox() orb.Bound {
	return orb.Bound{Min: orb.Point{-10, -5}, Max: orb.Point{10, 5}}
}

func newTestRepository(t *testing.T, serverURL string, mutate func(*Config)) *Repository {
	t.Helper()
	cfg := Config{
		URL:        serverURL,
		BBox:       testBBox(),
		RetryDelay: time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	repo, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := repo.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return repo
}

type capturedRequest struct {
	method        string
	contentType   string
	userAgent     string
	authorization string
	data          string
}

func capturePost(t *testing.T, r *http.Request) capturedRequest {
	t.Helper()
	if r.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", r.Method)
	}
	if err := r.ParseForm(); err != nil {
		t.Errorf("ParseForm: %v", err)
	}
	return capturedRequest{
		method:        r.Method,
		contentType:   r.Header.Get("Content-Type"),
		userAgent:     r.Header.Get("User-Agent"),
		authorization: r.Header.Get("Authorization"),
		data:          r.PostForm.Get("data"),
	}
}

func writeOverpass(t *testing.T, w http.ResponseWriter, timestamp string, elements ...string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w,
		`{"osm3s":{"timestamp_osm_base":%q},"elements":[%s]}`,
		timestamp, strings.Join(elements, ","))
}

func nodeElement(id int64, lat, lon float64, tags string) string {
	return fmt.Sprintf(`{"type":"node","id":%d,"lat":%v,"lon":%v,"tags":%s}`, id, lat, lon, tags)
}

func wayElement(id int64, nodes, geometry, tags string) string {
	return fmt.Sprintf(`{"type":"way","id":%d,"nodes":%s,"geometry":%s,"tags":%s}`, id, nodes, geometry, tags)
}

func collectNodes(t *testing.T, repo *Repository) ([]*osm.Node, error) {
	t.Helper()
	var nodes []*osm.Node
	for node, err := range repo.IterAddressNodes() {
		if err != nil {
			return nodes, err
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func collectWays(t *testing.T, repo *Repository) ([]osmrepo.Way, error) {
	t.Helper()
	var ways []osmrepo.Way
	for way, err := range repo.IterWays() {
		if err != nil {
			return ways, err
		}
		ways = append(ways, way)
	}
	return ways, nil
}

func TestAddressNodesRequestAndDecoding(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()

		writeOverpass(t, w, testTimestamp,
			nodeElement(101, 2.5, 1.5,
				`{"building":"yes","addr:street":"Main Street","addr:housenumber":"1","height":"12.5"}`),
			nodeElement(102, 2.6, 1.6, `{"building":"yes","addr:housenumber":"2"}`),
			`{"type":"way","id":200,"nodes":[1,2],"geometry":[{"lat":0,"lon":0},{"lat":0,"lon":1}],"tags":{"highway":"primary"}}`,
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.UserAgent = "rgeocache-test/1"
		c.Headers = map[string]string{"Authorization": "Bearer test-token"}
	})

	nodes, err := collectNodes(t, repo)
	if err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("got %d nodes, want 1", len(nodes))
	}
	node := nodes[0]
	if node.ID != 101 || node.Lat != 2.5 || node.Lon != 1.5 {
		t.Errorf("node = id %d (%v,%v), want id 101 (2.5,1.5)", node.ID, node.Lat, node.Lon)
	}
	if !node.Visible {
		t.Error("node is not visible")
	}
	wantTags := osm.Tags{
		{Key: "addr:housenumber", Value: "1"},
		{Key: "addr:street", Value: "Main Street"},
		{Key: "building", Value: "yes"},
		{Key: "height", Value: "12.5"},
	}
	if !tagsEqual(node.Tags, wantTags) {
		t.Errorf("tags = %v, want %v", node.Tags, wantTags)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(requests))
	}
	req := requests[0]
	if req.method != http.MethodPost {
		t.Errorf("method = %q, want POST", req.method)
	}
	if req.contentType != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", req.contentType)
	}
	if req.userAgent != "rgeocache-test/1" {
		t.Errorf("User-Agent = %q, want rgeocache-test/1", req.userAgent)
	}
	if req.authorization != "Bearer test-token" {
		t.Errorf("Authorization = %q, want the configured header", req.authorization)
	}
	if req.data != wantAddressQuery {
		t.Errorf("query =\n%s\nwant\n%s", req.data, wantAddressQuery)
	}
}

func TestQueryPrefixOptions(t *testing.T) {
	var mu sync.Mutex
	var data string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		data = req.data
		mu.Unlock()
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.QueryTimeout = 90 * time.Second
		c.MaxSize = 1048576
	})
	if _, err := collectNodes(t, repo); err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}

	mu.Lock()
	got := data
	mu.Unlock()
	want := `[out:json][timeout:90][maxsize:1048576];node["addr:housenumber"]["addr:street"]["building"](-5,-10,5,10);out body;`
	if got != want {
		t.Errorf("query =\n%s\nwant\n%s", got, want)
	}
}

func TestWaysRequestAndDecoding(t *testing.T) {
	var mu sync.Mutex
	var data string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		data = req.data
		mu.Unlock()

		writeOverpass(t, w, testTimestamp,
			wayElement(10, `[1,2,3]`,
				`[{"lat":0,"lon":0},{"lat":0,"lon":1},{"lat":0,"lon":2}]`,
				`{"highway":"primary"}`),
			wayElement(11, `[4,5,6,7,4]`,
				`[{"lat":10,"lon":20},{"lat":10,"lon":21},{"lat":11,"lon":21},{"lat":11,"lon":20},{"lat":10,"lon":20}]`,
				`{"building":"yes","addr:housenumber":"1","addr:street":"A"}`),
			// Matched by both selectors: the shared classifier makes it a
			// building.
			wayElement(12, `[8,9,10]`,
				`[{"lat":1,"lon":1},{"lat":1,"lon":2},{"lat":2,"lon":2}]`,
				`{"building":"yes","addr:housenumber":"2","addr:street":"A","highway":"residential"}`),
			wayElement(13, `[11,12]`,
				`[{"lat":3,"lon":3},{"lat":3,"lon":4}]`,
				`{"highway":"residential"}`),
			// Neither an addressable building nor a cached highway.
			wayElement(14, `[13,14]`,
				`[{"lat":4,"lon":4},{"lat":4,"lon":5}]`,
				`{"highway":"footway"}`),
			wayElement(15, `[15,16]`,
				`[{"lat":5,"lon":5},{"lat":5,"lon":6}]`,
				`{"building":"yes"}`),
			// Not a way at all.
			`{"type":"relation","id":30,"tags":{"type":"multipolygon","building":"yes"}}`,
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	ways, err := collectWays(t, repo)
	if err != nil {
		t.Fatalf("IterWays: %v", err)
	}
	if len(ways) != 4 {
		t.Fatalf("got %d ways, want 4", len(ways))
	}

	wantKinds := []osmrepo.WayKind{osmrepo.WayRoad, osmrepo.WayBuilding, osmrepo.WayBuilding, osmrepo.WayRoad}
	wantIDs := []osm.WayID{10, 11, 12, 13}
	for i, way := range ways {
		if way.Kind != wantKinds[i] {
			t.Errorf("way %d kind = %v, want %v", i, way.Kind, wantKinds[i])
		}
		if way.Object == nil {
			t.Fatalf("way %d object is nil", i)
		}
		if way.Object.ID != wantIDs[i] {
			t.Errorf("way %d id = %d, want %d", i, way.Object.ID, wantIDs[i])
		}
		if !way.Object.Visible {
			t.Errorf("way %d is not visible", i)
		}
	}

	road := ways[0].Object
	if len(road.Nodes) != 3 {
		t.Fatalf("road has %d nodes, want 3", len(road.Nodes))
	}
	for i, wantID := range []osm.NodeID{1, 2, 3} {
		node := road.Nodes[i]
		if node.ID != wantID || node.Lat != 0 || node.Lon != float64(i) {
			t.Errorf("road node %d = id %d (%v,%v), want id %d (0,%d)",
				i, node.ID, node.Lat, node.Lon, wantID, i)
		}
	}

	building := ways[1].Object
	if len(building.Nodes) != 5 {
		t.Fatalf("building has %d nodes, want the 5 stored ring vertices", len(building.Nodes))
	}
	for i, wantID := range []osm.NodeID{4, 5, 6, 7, 4} {
		if building.Nodes[i].ID != wantID {
			t.Errorf("building node %d id = %d, want %d", i, building.Nodes[i].ID, wantID)
		}
	}
	if building.Nodes[0].Lat != building.Nodes[4].Lat || building.Nodes[0].Lon != building.Nodes[4].Lon {
		t.Errorf("closing vertex was not preserved: first %v last %v", building.Nodes[0], building.Nodes[4])
	}
	wantTags := osm.Tags{
		{Key: "addr:housenumber", Value: "1"},
		{Key: "addr:street", Value: "A"},
		{Key: "building", Value: "yes"},
	}
	if !tagsEqual(building.Tags, wantTags) {
		t.Errorf("building tags = %v, want %v", building.Tags, wantTags)
	}

	if got := ways[2].Object.Tags.Find("highway"); got != "residential" {
		t.Errorf("both-selectors way highway = %q, want residential", got)
	}

	mu.Lock()
	got := data
	mu.Unlock()
	if got != wantWaysQuery {
		t.Errorf("query =\n%s\nwant\n%s", got, wantWaysQuery)
	}
}

func TestWayGeometryMismatch(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		writeOverpass(t, w, testTimestamp,
			// A road with a shifted geometry is unusable and must be dropped.
			wayElement(20, `[1,2,3]`,
				`[{"lat":0,"lon":0},{"lat":0,"lon":1}]`,
				`{"highway":"primary"}`),
			// A building keeps its coordinates and drops the ids.
			wayElement(21, `[4,5]`,
				`[{"lat":1,"lon":1},{"lat":1,"lon":2},{"lat":2,"lon":2}]`,
				`{"building":"yes","addr:housenumber":"7","addr:street":"B"}`),
			// Without node ids the same rule applies.
			wayElement(22, `null`,
				`[{"lat":3,"lon":3},{"lat":3,"lon":4},{"lat":4,"lon":4}]`,
				`{"building":"yes","addr:housenumber":"8","addr:street":"B"}`),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = logger })

	ways, err := collectWays(t, repo)
	if err != nil {
		t.Fatalf("IterWays: %v", err)
	}
	if len(ways) != 2 {
		t.Fatalf("got %d ways, want 2 (the road is skipped)", len(ways))
	}
	for i, way := range ways {
		if way.Kind != osmrepo.WayBuilding {
			t.Errorf("way %d kind = %v, want building", i, way.Kind)
		}
		if len(way.Object.Nodes) != 3 {
			t.Fatalf("way %d has %d nodes, want 3", i, len(way.Object.Nodes))
		}
		for j, node := range way.Object.Nodes {
			if node.ID != 0 {
				t.Errorf("way %d node %d id = %d, want 0", i, j, node.ID)
			}
			if node.Lat == 0 && node.Lon == 0 {
				// Coordinates are preserved as decoded; the first point of
				// way 21 is (1,1) and of way 22 (3,3), so nothing should be
				// zero in either.
				t.Errorf("way %d node %d lost its coordinates", i, j)
			}
		}
	}
	if ways[0].Object.Nodes[2].Lat != 2 || ways[0].Object.Nodes[2].Lon != 2 {
		t.Errorf("building 21 last vertex = %v, want (2,2)", ways[0].Object.Nodes[2])
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "skipping road way whose node ids do not match its geometry") {
		t.Errorf("missing road mismatch warning in logs:\n%s", logs)
	}
	if !strings.Contains(logs, "using coordinates only") {
		t.Errorf("missing building mismatch warning in logs:\n%s", logs)
	}
}

func TestWayShortOrMissingGeometry(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		writeOverpass(t, w, testTimestamp,
			wayElement(30, `[1]`, `[]`, `{"highway":"primary"}`),
			wayElement(31, `[2]`, `[{"lat":0,"lon":0}]`, `{"highway":"primary"}`),
			`{"type":"way","id":32,"nodes":[3,4],"tags":{"building":"yes","addr:housenumber":"1","addr:street":"A"}}`,
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.Logger = logger })

	ways, err := collectWays(t, repo)
	if err != nil {
		t.Fatalf("IterWays: %v", err)
	}
	if len(ways) != 0 {
		t.Fatalf("got %d ways, want none", len(ways))
	}
	if got := strings.Count(logBuf.String(), "fewer than 2 geometry points"); got != 3 {
		t.Errorf("got %d short-geometry warnings, want 3:\n%s", got, logBuf.String())
	}
}

func TestRemarkIsError(t *testing.T) {
	var mu sync.Mutex
	calls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w,
			`{"osm3s":{"timestamp_osm_base":%q},"remark":"runtime error: Query timed out in \"query\" at line 1","elements":[%s]}`,
			testTimestamp,
			nodeElement(1, 1, 1, `{"building":"yes","addr:housenumber":"1","addr:street":"A"}`))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	nodes, err := collectNodes(t, repo)
	if err == nil {
		t.Fatal("expected a remark error")
	}
	if len(nodes) != 0 {
		t.Errorf("got %d nodes, want none before the error", len(nodes))
	}
	if !strings.Contains(err.Error(), "remark") || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want the remark text", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("got %d requests, want 1 (a remark is not retried)", calls)
	}
}

func TestNonJSONResponseIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<html><body>Gateway error</body></html>")
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	_, err := collectNodes(t, repo)
	if err == nil {
		t.Fatal("expected a decode error")
	}
	if !strings.Contains(err.Error(), "decode response") {
		t.Errorf("error = %v, want a decode error", err)
	}
	if !strings.Contains(err.Error(), "Gateway error") {
		t.Errorf("error = %v, want the response body", err)
	}
}

func TestRetryOnServerError(t *testing.T) {
	var mu sync.Mutex
	attempts := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()

		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream failure")
			return
		}
		writeOverpass(t, w, testTimestamp,
			nodeElement(7, 1, 2, `{"building":"yes","addr:housenumber":"1","addr:street":"A"}`))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 3
		c.RetryDelay = time.Millisecond
	})

	nodes, err := collectNodes(t, repo)
	if err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Errorf("got %d nodes, want 1", len(nodes))
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Errorf("got %d attempts, want 2 (one retry)", attempts)
	}
}

func TestRetryOnTooManyRequests(t *testing.T) {
	var mu sync.Mutex
	attempts := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()

		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
			return
		}
		writeOverpass(t, w, testTimestamp,
			nodeElement(8, 1, 2, `{"building":"yes","addr:housenumber":"1","addr:street":"A"}`))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 1
		c.RetryDelay = time.Millisecond
	})

	nodes, err := collectNodes(t, repo)
	if err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Errorf("got %d nodes, want 1", len(nodes))
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Errorf("got %d attempts, want 2 (one retry)", attempts)
	}
}

func TestRetryExhausted(t *testing.T) {
	var mu sync.Mutex
	attempts := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		attempts++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "maintenance")
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 2
		c.RetryDelay = time.Millisecond
	})

	_, err := collectNodes(t, repo)
	if err == nil {
		t.Fatal("expected an error after retries were exhausted")
	}
	if !strings.Contains(err.Error(), "failed after 3 attempts") {
		t.Errorf("error = %v, want the attempt count", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 {
		t.Errorf("got %d attempts, want 3", attempts)
	}
}

func TestBadRequestIsNotRetried(t *testing.T) {
	var mu sync.Mutex
	attempts := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		attempts++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "parse error: syntax error")
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 3
		c.RetryDelay = time.Millisecond
	})

	_, err := collectNodes(t, repo)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("error = %v, want the HTTP status", err)
	}
	if !strings.Contains(err.Error(), "parse error") {
		t.Errorf("error = %v, want the response body", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Errorf("got %d attempts, want 1 (no retry for 400)", attempts)
	}
}

func TestTimestampChangeBetweenStreams(t *testing.T) {
	const otherTimestamp = "2026-02-03T04:05:06Z"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		if strings.Contains(req.data, "node[") {
			writeOverpass(t, w, testTimestamp,
				nodeElement(1, 1, 1, `{"building":"yes","addr:housenumber":"1","addr:street":"A"}`))
			return
		}
		writeOverpass(t, w, otherTimestamp,
			wayElement(10, `[1,2]`, `[{"lat":0,"lon":0},{"lat":0,"lon":1}]`, `{"highway":"primary"}`))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	if _, err := collectNodes(t, repo); err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	ways, err := collectWays(t, repo)
	if err == nil {
		t.Fatal("expected a timestamp change error")
	}
	if len(ways) != 0 {
		t.Errorf("got %d ways, want none before the error", len(ways))
	}
	if !strings.Contains(err.Error(), "timestamp changed") {
		t.Errorf("error = %v, want a timestamp change error", err)
	}
	if !strings.Contains(err.Error(), testTimestamp) || !strings.Contains(err.Error(), otherTimestamp) {
		t.Errorf("error = %v, want both timestamps", err)
	}
}

func TestMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	if md := repo.Metadata(); md.Source != "overpass" || !md.DateCreated.IsZero() {
		t.Errorf("metadata before any response = %+v, want overpass with a zero date", md)
	}
	if _, err := collectNodes(t, repo); err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}

	md := repo.Metadata()
	if md.Source != "overpass" {
		t.Errorf("Source = %q, want overpass", md.Source)
	}
	want, err := time.Parse(time.RFC3339, testTimestamp)
	if err != nil {
		t.Fatalf("parse test timestamp: %v", err)
	}
	if !md.DateCreated.Equal(want) {
		t.Errorf("DateCreated = %v, want %v", md.DateCreated, want)
	}
}

func TestUnparseableTimestampIsPinnedRaw(t *testing.T) {
	const rawTimestamp = "2026-01-02 03:04:05 UTC"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		elements := []string{}
		if strings.Contains(req.data, "way[") {
			elements = append(elements,
				wayElement(10, `[1,2]`, `[{"lat":0,"lon":0},{"lat":0,"lon":1}]`, `{"highway":"primary"}`))
		}
		writeOverpass(t, w, rawTimestamp, elements...)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	if _, err := collectNodes(t, repo); err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	// The identical unparseable raw value must still pin and compare equal.
	if _, err := collectWays(t, repo); err != nil {
		t.Fatalf("IterWays: %v", err)
	}
	if md := repo.Metadata(); !md.DateCreated.IsZero() {
		t.Errorf("DateCreated = %v, want zero for an unparseable timestamp", md.DateCreated)
	}
}

func TestEmptyTimestampIsIgnored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		if strings.Contains(req.data, "node[") {
			writeOverpass(t, w, "")
			return
		}
		writeOverpass(t, w, testTimestamp,
			wayElement(10, `[1,2]`, `[{"lat":0,"lon":0},{"lat":0,"lon":1}]`, `{"highway":"primary"}`))
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	if _, err := collectNodes(t, repo); err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	if md := repo.Metadata(); !md.DateCreated.IsZero() {
		t.Errorf("DateCreated = %v, want zero after an empty timestamp", md.DateCreated)
	}
	if _, err := collectWays(t, repo); err != nil {
		t.Fatalf("IterWays: %v", err)
	}
	want, err := time.Parse(time.RFC3339, testTimestamp)
	if err != nil {
		t.Fatalf("parse test timestamp: %v", err)
	}
	if md := repo.Metadata(); !md.DateCreated.Equal(want) {
		t.Errorf("DateCreated = %v, want the first non-empty timestamp %v", md.DateCreated, want)
	}
}

func TestStubs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	ids := []osm.NodeID{1, 2, 3}
	dst := make([]osmrepo.NodeCoord, len(ids))
	if err := repo.NodeCoords(ids, dst); err != nil {
		t.Fatalf("NodeCoords: %v", err)
	}
	for i, coord := range dst {
		if coord.Found || coord.Lat != 0 || coord.Lon != 0 {
			t.Errorf("NodeCoords[%d] = %+v, want a missing coordinate", i, coord)
		}
	}

	relations := 0
	for _, err := range repo.IterRelations() {
		if err != nil {
			t.Errorf("IterRelations: %v", err)
		}
		relations++
	}
	if relations != 0 {
		t.Errorf("got %d relations, want none", relations)
	}

	for _, rel := range []*osm.Relation{nil, {ID: 42}} {
		poly, err := repo.RelationPolygon(rel)
		if !errors.Is(err, osmrepo.ErrNotFound) {
			t.Errorf("RelationPolygon = %v, %v; want ErrNotFound", poly, err)
		}
		if poly != nil {
			t.Errorf("RelationPolygon = %v, want nil", poly)
		}
	}

	if got := repo.Counts(); got != (osmrepo.Counts{}) {
		t.Errorf("Counts = %+v, want zero", got)
	}
	if got := repo.Stats(); got != (osmrepo.CoordCacheStats{}) {
		t.Errorf("Stats = %+v, want zero", got)
	}
}

func TestConfigValidation(t *testing.T) {
	if _, err := New(Config{BBox: testBBox()}); err == nil {
		t.Error("New without URL succeeded, want a validation error")
	}
	for _, u := range []string{"://missing-scheme", "ftp://example.com/api", "example.com/api", "http://", "/interpreter"} {
		if _, err := New(Config{URL: u, BBox: testBBox()}); err == nil {
			t.Errorf("URL %q: New succeeded, want a validation error", u)
		}
	}

	cases := []struct {
		name string
		bbox orb.Bound
	}{
		{"zero", orb.Bound{}},
		{"nan lon", orb.Bound{Min: orb.Point{math.NaN(), -1}, Max: orb.Point{1, 1}}},
		{"inf lat", orb.Bound{Min: orb.Point{-1, -1}, Max: orb.Point{1, math.Inf(1)}}},
		{"inverted lon", orb.Bound{Min: orb.Point{2, -1}, Max: orb.Point{1, 1}}},
		{"inverted lat", orb.Bound{Min: orb.Point{-1, 2}, Max: orb.Point{1, 1}}},
		{"equal lon", orb.Bound{Min: orb.Point{1, -1}, Max: orb.Point{1, 1}}},
		{"equal lat", orb.Bound{Min: orb.Point{-1, 1}, Max: orb.Point{1, 1}}},
	}
	for _, tc := range cases {
		if _, err := New(Config{URL: "http://example.com", BBox: tc.bbox}); err == nil {
			t.Errorf("%s: New succeeded, want a validation error", tc.name)
		}
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg := Config{URL: "http://example.com/interpreter", BBox: testBBox()}
	repo, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = repo.Close() }()

	if repo.timeout != 5*time.Minute {
		t.Errorf("Timeout = %v, want 5m", repo.timeout)
	}
	if repo.queryTimeout != 180*time.Second {
		t.Errorf("QueryTimeout = %v, want 180s", repo.queryTimeout)
	}
	if repo.maxSize != 0 {
		t.Errorf("MaxSize = %d, want 0", repo.maxSize)
	}
	if repo.userAgent != DefaultUserAgent {
		t.Errorf("UserAgent = %q, want %q", repo.userAgent, DefaultUserAgent)
	}
	if !strings.Contains(repo.userAgent, "rgeocache") {
		t.Errorf("UserAgent = %q, want it to contain rgeocache", repo.userAgent)
	}
	if repo.maxRetries != 3 {
		t.Errorf("MaxRetries = %d, want 3", repo.maxRetries)
	}
	if repo.retryDelay != time.Second {
		t.Errorf("RetryDelay = %v, want 1s", repo.retryDelay)
	}
	if repo.logger == nil {
		t.Error("Logger is nil")
	}
	if repo.client == nil || repo.client.Timeout != 5*time.Minute {
		t.Errorf("HTTP client = %+v, want a client with the configured timeout", repo.client)
	}
	if repo.headers != nil {
		t.Errorf("Headers = %v, want nil", repo.headers)
	}
}

func TestConfigNormalizesNegativeValues(t *testing.T) {
	repo, err := New(Config{
		URL:          "http://example.com/interpreter",
		BBox:         testBBox(),
		Timeout:      -time.Second,
		QueryTimeout: -time.Second,
		MaxSize:      -1,
		MaxRetries:   -1,
		RetryDelay:   -time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = repo.Close() }()

	if repo.timeout != DefaultTimeout || repo.queryTimeout != DefaultQueryTimeout ||
		repo.maxSize != 0 || repo.maxRetries != DefaultMaxRetries || repo.retryDelay != DefaultRetryDelay {
		t.Errorf("negative values were not replaced by defaults: %+v", repo)
	}
}

func TestHeadersAreCopied(t *testing.T) {
	headers := map[string]string{"Authorization": "Bearer a"}
	cfg := Config{URL: "http://example.com/interpreter", BBox: testBBox(), Headers: headers}
	repo, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = repo.Close() }()

	headers["Authorization"] = "Bearer b"
	if got := repo.headers["Authorization"]; got != "Bearer a" {
		t.Errorf("stored header = %q, want the value from construction", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	if d, ok := parseRetryAfter("2"); !ok || d != 2*time.Second {
		t.Errorf(`parseRetryAfter("2") = %v, %v; want 2s, true`, d, ok)
	}
	if d, ok := parseRetryAfter("0"); !ok || d != 0 {
		t.Errorf(`parseRetryAfter("0") = %v, %v; want 0, true`, d, ok)
	}
	for _, value := range []string{"", "-1", "soon", "Wed, 21 Oct 2015 07:28:00 GMT"} {
		if d, ok := parseRetryAfter(value); ok {
			t.Errorf("parseRetryAfter(%q) = %v, true; want false", value, d)
		}
	}
}

func TestQueryTimeoutSeconds(t *testing.T) {
	for _, tc := range []struct {
		in   time.Duration
		want int64
	}{
		{180 * time.Second, 180},
		{90 * time.Second, 90},
		{1500 * time.Millisecond, 2},
		{time.Second, 1},
		{time.Millisecond, 1},
	} {
		if got := queryTimeoutSeconds(tc.in); got != tc.want {
			t.Errorf("queryTimeoutSeconds(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// tagsEqual reports whether two sorted tag slices are equal.
func tagsEqual(a, b osm.Tags) bool {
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
