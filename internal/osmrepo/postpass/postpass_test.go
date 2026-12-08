package postpass

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

const testTimestamp = "2026-01-02T03:04:05Z"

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
	method      string
	contentType string
	userAgent   string
	data        string
	geojson     string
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
		method:      r.Method,
		contentType: r.Header.Get("Content-Type"),
		userAgent:   r.Header.Get("User-Agent"),
		data:        r.PostForm.Get("data"),
		geojson:     r.PostForm.Get("options[geojson]"),
	}
}

func writePostpass(t *testing.T, w http.ResponseWriter, timestamp string, rows ...string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w,
		`{"postpass_properties":{"timestamp":%q},"result":[%s]}`,
		timestamp, strings.Join(rows, ","))
}

func nodeJSON(id int64, lon, lat float64, tags string) string {
	return fmt.Sprintf(`{"id":%d,"lon":%v,"lat":%v,"tags":%s}`, id, lon, lat, tags)
}

func TestIterNodesPagination(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		n := len(requests)
		mu.Unlock()

		switch n {
		case 1:
			writePostpass(t, w, testTimestamp,
				nodeJSON(101, 1.5, 2.5, `{"addr:housenumber":"1","addr:street":"Main Street","building":"yes","height":12.5,"shop":true,"note":null}`),
				nodeJSON(105, 3.5, 4.5, `{"addr:housenumber":"2","addr:street":"Other Street","building":"house"}`),
			)
		case 2:
			writePostpass(t, w, testTimestamp,
				nodeJSON(110, 5.5, 6.5, `{"addr:housenumber":"3","addr:street":"Third Street","building":"yes"}`),
			)
		default:
			t.Errorf("unexpected request %d", n)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.PageSize = 2 })

	var nodes []*osm.Node
	for node, err := range repo.IterNodes() {
		if err != nil {
			t.Fatalf("IterNodes: %v", err)
		}
		nodes = append(nodes, node)
	}

	if len(nodes) != 3 {
		t.Fatalf("got %d nodes, want 3", len(nodes))
	}
	want := []struct {
		id       osm.NodeID
		lon, lat float64
	}{
		{101, 1.5, 2.5},
		{105, 3.5, 4.5},
		{110, 5.5, 6.5},
	}
	for i, w := range want {
		if nodes[i].ID != w.id || nodes[i].Lon != w.lon || nodes[i].Lat != w.lat {
			t.Errorf("node %d = id %d (%v,%v), want id %d (%v,%v)",
				i, nodes[i].ID, nodes[i].Lon, nodes[i].Lat, w.id, w.lon, w.lat)
		}
		if !nodes[i].Visible {
			t.Errorf("node %d is not visible", i)
		}
	}

	wantTags := osm.Tags{
		{Key: "addr:housenumber", Value: "1"},
		{Key: "addr:street", Value: "Main Street"},
		{Key: "building", Value: "yes"},
		{Key: "height", Value: "12.5"},
		{Key: "shop", Value: "true"},
	}
	if !slices.Equal(nodes[0].Tags, wantTags) {
		t.Errorf("tags = %v, want %v", nodes[0].Tags, wantTags)
	}

	if len(requests) != 2 {
		t.Fatalf("got %d requests, want 2", len(requests))
	}
	first := requests[0]
	if first.contentType != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", first.contentType)
	}
	if first.userAgent == "" {
		t.Error("User-Agent is empty")
	}
	if !strings.Contains(first.userAgent, "rgeocache") {
		t.Errorf("User-Agent = %q, want it to contain rgeocache", first.userAgent)
	}
	if first.geojson != "false" {
		t.Errorf("options[geojson] = %q, want false", first.geojson)
	}
	if !strings.Contains(first.data, "ST_MakeEnvelope(-10,-5,10,5,4326)") {
		t.Errorf("first query has no bbox envelope:\n%s", first.data)
	}
	if !strings.Contains(first.data, "osm_id > 0") {
		t.Errorf("first query has no initial keyset:\n%s", first.data)
	}
	if !strings.Contains(first.data, "LIMIT 2") {
		t.Errorf("first query has no page limit:\n%s", first.data)
	}
	if !strings.Contains(requests[1].data, "osm_id > 105") {
		t.Errorf("second query does not continue after the last id of page 1:\n%s", requests[1].data)
	}
	if !strings.Contains(requests[1].data, "ST_MakeEnvelope(-10,-5,10,5,4326)") {
		t.Errorf("second query has no bbox envelope:\n%s", requests[1].data)
	}
}

func TestGetNode(t *testing.T) {
	var mu sync.Mutex
	var queries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		queries = append(queries, req.data)
		n := len(queries)
		mu.Unlock()

		if n == 1 {
			writePostpass(t, w, testTimestamp,
				nodeJSON(42, 30.5, 50.5, `{"addr:housenumber":"7","addr:street":"Tverskaya","building":"yes"}`),
			)
			return
		}
		writePostpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)

	node, err := repo.GetNode(42)
	if err != nil {
		t.Fatalf("GetNode(42): %v", err)
	}
	if node.ID != 42 || node.Lon != 30.5 || node.Lat != 50.5 {
		t.Errorf("GetNode(42) = id %d (%v,%v)", node.ID, node.Lon, node.Lat)
	}
	if got, want := node.Tags.Find("addr:street"), "Tverskaya"; got != want {
		t.Errorf("addr:street = %q, want %q", got, want)
	}

	query := queries[0]
	if !strings.Contains(query, "osm_id = 42") {
		t.Errorf("query does not filter by id:\n%s", query)
	}
	if !strings.Contains(query, "LIMIT 1") {
		t.Errorf("query has no LIMIT 1:\n%s", query)
	}
	if strings.Contains(query, "ST_MakeEnvelope") {
		t.Errorf("GetNode query unexpectedly has a bbox:\n%s", query)
	}

	if _, err := repo.GetNode(43); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("GetNode(43) error = %v, want osmrepo.ErrNotFound", err)
	}
}

func TestTimestampChangeBetweenPages(t *testing.T) {
	var mu sync.Mutex
	page := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		mu.Lock()
		page++
		n := page
		mu.Unlock()

		switch n {
		case 1:
			writePostpass(t, w, testTimestamp,
				nodeJSON(1, 0.5, 0.5, `{"addr:housenumber":"1","addr:street":"A","building":"yes"}`),
				nodeJSON(2, 0.6, 0.5, `{"addr:housenumber":"2","addr:street":"A","building":"yes"}`),
			)
		case 2:
			writePostpass(t, w, "2026-02-03T04:05:06Z",
				nodeJSON(3, 0.7, 0.5, `{"addr:housenumber":"3","addr:street":"A","building":"yes"}`),
			)
		default:
			t.Errorf("unexpected request %d", n)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.PageSize = 2 })

	var nodes int
	var gotErr error
	for node, err := range repo.IterNodes() {
		if err != nil {
			gotErr = err
			break
		}
		if node != nil {
			nodes++
		}
	}
	if nodes != 2 {
		t.Errorf("got %d nodes before the error, want 2", nodes)
	}
	if gotErr == nil {
		t.Fatal("expected a replication timestamp error")
	}
	if !strings.Contains(gotErr.Error(), "replication timestamp changed") {
		t.Errorf("error = %v, want a replication timestamp error", gotErr)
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
		writePostpass(t, w, testTimestamp,
			nodeJSON(7, 1, 2, `{"addr:housenumber":"1","addr:street":"A","building":"yes"}`),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 3
		c.RetryDelay = time.Millisecond
	})

	var nodes int
	for node, err := range repo.IterNodes() {
		if err != nil {
			t.Fatalf("IterNodes: %v", err)
		}
		if node != nil {
			nodes++
		}
	}
	if nodes != 1 {
		t.Errorf("got %d nodes, want 1", nodes)
	}
	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 2 {
		t.Errorf("got %d attempts, want 2 (one retry)", got)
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
		_, _ = io.WriteString(w, "syntax error at or near SELECT")
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 3
		c.RetryDelay = time.Millisecond
	})

	var gotErr error
	for _, err := range repo.IterNodes() {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(gotErr.Error(), "400") {
		t.Errorf("error = %v, want it to contain the HTTP status", gotErr)
	}
	if !strings.Contains(gotErr.Error(), "syntax error") {
		t.Errorf("error = %v, want it to contain the response body", gotErr)
	}
	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 1 {
		t.Errorf("got %d attempts, want 1 (no retry for 400)", got)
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
		writePostpass(t, w, testTimestamp,
			nodeJSON(8, 1, 2, `{"addr:housenumber":"1","addr:street":"A","building":"yes"}`),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.MaxRetries = 1
		c.RetryDelay = time.Millisecond
	})

	var nodes int
	for node, err := range repo.IterNodes() {
		if err != nil {
			t.Fatalf("IterNodes: %v", err)
		}
		if node != nil {
			nodes++
		}
	}
	if nodes != 1 {
		t.Errorf("got %d nodes, want 1", nodes)
	}
	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 2 {
		t.Errorf("got %d attempts, want 2 (one retry)", got)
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

func TestMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		writePostpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)
	for range repo.IterNodes() {
		break
	}

	md := repo.Metadata()
	if md.Source != "postpass" {
		t.Errorf("Source = %q, want postpass", md.Source)
	}
	want, err := time.Parse(time.RFC3339, testTimestamp)
	if err != nil {
		t.Fatalf("parse test timestamp: %v", err)
	}
	if !md.DateCreated.Equal(want) {
		t.Errorf("DateCreated = %v, want %v", md.DateCreated, want)
	}
}

func TestEmptyTimestampIsIgnored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		writePostpass(t, w, "",
			nodeJSON(1, 0.5, 0.5, `{"addr:housenumber":"1","addr:street":"A","building":"yes"}`),
		)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, nil)
	var nodes int
	for node, err := range repo.IterNodes() {
		if err != nil {
			t.Fatalf("IterNodes: %v", err)
		}
		if node != nil {
			nodes++
		}
	}
	if nodes != 1 {
		t.Errorf("got %d nodes, want 1", nodes)
	}
	if md := repo.Metadata(); !md.DateCreated.IsZero() {
		t.Errorf("DateCreated = %v, want zero for an empty timestamp", md.DateCreated)
	}
}

func TestConfigValidation(t *testing.T) {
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
	}
	for _, tc := range cases {
		if _, err := New(Config{URL: "http://example.com", BBox: tc.bbox}); err == nil {
			t.Errorf("%s: New succeeded, want a validation error", tc.name)
		}
	}

	badURLs := []string{"://missing-scheme", "ftp://example.com/api", "example.com/api"}
	for _, u := range badURLs {
		if _, err := New(Config{URL: u, BBox: testBBox()}); err == nil {
			t.Errorf("URL %q: New succeeded, want a validation error", u)
		}
	}
}

func TestConfigDefaults(t *testing.T) {
	repo, err := New(Config{BBox: testBBox()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = repo.Close() }()

	if repo.url != DefaultURL {
		t.Errorf("URL = %q, want %q", repo.url, DefaultURL)
	}
	if repo.pageSize != DefaultPageSize {
		t.Errorf("PageSize = %d, want %d", repo.pageSize, DefaultPageSize)
	}
	if repo.timeout != DefaultTimeout {
		t.Errorf("Timeout = %v, want %v", repo.timeout, DefaultTimeout)
	}
	if repo.userAgent != DefaultUserAgent {
		t.Errorf("UserAgent = %q, want %q", repo.userAgent, DefaultUserAgent)
	}
	if repo.maxRetries != DefaultMaxRetries {
		t.Errorf("MaxRetries = %d, want %d", repo.maxRetries, DefaultMaxRetries)
	}
	if repo.retryDelay != DefaultRetryDelay {
		t.Errorf("RetryDelay = %v, want %v", repo.retryDelay, DefaultRetryDelay)
	}
	if repo.client == nil {
		t.Error("HTTP client is nil")
	}
}

func TestPageSizeClamp(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want int
	}{
		{100000, MaxPageSize},
		{MaxPageSize + 1, MaxPageSize},
		{1, 1},
		{0, DefaultPageSize},
		{-1, DefaultPageSize},
	} {
		repo, err := New(Config{BBox: testBBox(), PageSize: tc.in})
		if err != nil {
			t.Fatalf("New(PageSize=%d): %v", tc.in, err)
		}
		if repo.pageSize != tc.want {
			t.Errorf("PageSize %d normalized to %d, want %d", tc.in, repo.pageSize, tc.want)
		}
		_ = repo.Close()
	}
}

func TestWaysAndRelationsUnsupported(t *testing.T) {
	repo := newTestRepository(t, "http://127.0.0.1:1", nil)

	var wayCalls int
	for way, err := range repo.IterWays() {
		wayCalls++
		if way != nil {
			t.Errorf("IterWays yielded %v, want nil", way)
		}
		if !errors.Is(err, osmrepo.ErrUnsupported) {
			t.Errorf("IterWays error = %v, want osmrepo.ErrUnsupported", err)
		}
	}
	if wayCalls != 1 {
		t.Errorf("IterWays yielded %d times, want 1", wayCalls)
	}

	var relCalls int
	for rel, err := range repo.IterRelations() {
		relCalls++
		if rel != nil {
			t.Errorf("IterRelations yielded %v, want nil", rel)
		}
		if !errors.Is(err, osmrepo.ErrUnsupported) {
			t.Errorf("IterRelations error = %v, want osmrepo.ErrUnsupported", err)
		}
	}
	if relCalls != 1 {
		t.Errorf("IterRelations yielded %d times, want 1", relCalls)
	}
}

func TestCountsAreZero(t *testing.T) {
	repo := newTestRepository(t, "http://127.0.0.1:1", nil)
	if got := repo.CountNodes(); got != 0 {
		t.Errorf("CountNodes = %d, want 0", got)
	}
	if got := repo.CountWays(); got != 0 {
		t.Errorf("CountWays = %d, want 0", got)
	}
	if got := repo.CountRelations(); got != 0 {
		t.Errorf("CountRelations = %d, want 0", got)
	}
}
