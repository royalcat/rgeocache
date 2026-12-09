package overpass

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

const (
	// zoneSelectorsQL is the literal area filter block of the is_in query,
	// kept verbatim so the test pins the QL the live endpoint is expected to
	// accept.
	zoneSelectorsQL = `(area._["admin_level"~"^(2|4)$"];` +
		`area._["place"~"^(city|town|village|hamlet|isolated_dwelling|farm)$"];);`

	wantZoneSampleCenterQuery = `[out:json][timeout:180];is_in(0,0);` +
		zoneSelectorsQL + `rel(pivot);out ids;`

	wantZoneMarginQuery = `[out:json][timeout:180];` +
		`rel["type"~"^(boundary|multipolygon)$"]` +
		`["place"~"^(city|town|village|hamlet|isolated_dwelling|farm)$"]` +
		`(-5.5,-10.5,5.5,10.5);out ids;`
)

// zoneSampleQL renders the expected is_in query for one lat,lon pair.
func zoneSampleQL(lat, lon string) string {
	return `[out:json][timeout:180];is_in(` + lat + `,` + lon + `);` +
		zoneSelectorsQL + `rel(pivot);out ids;`
}

// zoneFetchQL renders the expected id-list fetch query.
func zoneFetchQL(ids ...int64) string {
	list := make([]string, len(ids))
	for i, id := range ids {
		list[i] = strconv.FormatInt(id, 10)
	}
	return `[out:json][timeout:180];rel(id:` + strings.Join(list, ",") + `);` +
		`out body;way(r);out body geom asc;`
}

// zoneIDElement renders the type/id-only element an out ids response carries.
func zoneIDElement(id int64) string {
	return fmt.Sprintf(`{"type":"relation","id":%d}`, id)
}

func TestZoneDiscoveryAndRelationMerging(t *testing.T) {
	var mu sync.Mutex
	var requests []capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()

		switch {
		case strings.Contains(req.data, "is_in("):
			if req.data != wantZoneSampleCenterQuery {
				t.Errorf("is_in query =\n%s\nwant\n%s", req.data, wantZoneSampleCenterQuery)
			}
			writeOverpass(t, w, testTimestamp, zoneIDElement(901), zoneIDElement(902))
		case strings.Contains(req.data, "out ids"):
			if req.data != wantZoneMarginQuery {
				t.Errorf("margin query =\n%s\nwant\n%s", req.data, wantZoneMarginQuery)
			}
			// 902 is discovered twice and 901 only by is_in: the fetch must
			// list every id once, ascending.
			writeOverpass(t, w, testTimestamp, zoneIDElement(903), zoneIDElement(902))
		case strings.Contains(req.data, "rel(id:"):
			if want := zoneFetchQL(901, 902, 903); req.data != want {
				t.Errorf("fetch query =\n%s\nwant\n%s", req.data, want)
			}
			// Deliberately out of id order, to prove the merge sorts.
			writeOverpass(t, w, testTimestamp,
				relationElement(903,
					`{"type":"multipolygon","place":"village","name":"Village"}`,
					memberElement("way", 603, "outer")),
				relationElement(901,
					`{"type":"boundary","boundary":"administrative","admin_level":"2","name":"Country"}`,
					memberElement("way", 601, "outer")),
				relationElement(902,
					`{"type":"multipolygon","place":"town","landuse":"industrial","building":"yes","addr:housenumber":"1","addr:street":"A","name":"Mixed Town"}`,
					memberElement("way", 602, "outer")),
				squareWay(601, 1, 1, 1),
				squareWay(602, 2, 2, 1),
				squareWay(603, 3, 3, 1),
			)
		case strings.Contains(req.data, "out tags"):
			writeOverpass(t, w, testTimestamp,
				relationElement(700, `{"type":"route","route":"bus","name":"Route 1","name:ru":"Маршрут 1"}`))
		default:
			if req.data != wantRelationsQuery {
				t.Errorf("geometry query =\n%s\nwant\n%s", req.data, wantRelationsQuery)
			}
			writeOverpass(t, w, testTimestamp,
				relationElement(500,
					`{"type":"multipolygon","building":"yes","addr:housenumber":"10","addr:street":"Main Street"}`,
					memberElement("way", 501, "outer")),
				squareWay(501, 1, 1, 1),
			)
		}
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.Locale = "ru"
		c.ZoneSampleGrid = 1
	})

	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	wantIDs := []osm.RelationID{500, 700, 901, 902, 903}
	if got := relationIDs(relations); !equalRelationIDs(got, wantIDs) {
		t.Fatalf("relation ids = %v, want %v", got, wantIDs)
	}

	mu.Lock()
	if len(requests) != 5 {
		t.Fatalf("got %d requests, want geometry, sample, margin, fetch and translation", len(requests))
	}
	wantQueries := []string{
		wantRelationsQuery,
		wantZoneSampleCenterQuery,
		wantZoneMarginQuery,
		zoneFetchQL(901, 902, 903),
		wantTranslationsQuery,
	}
	for i, want := range wantQueries {
		if requests[i].data != want {
			t.Errorf("request %d =\n%s\nwant\n%s", i, requests[i].data, want)
		}
	}
	mu.Unlock()

	byID := make(map[osm.RelationID]osmrepo.Relation, len(relations))
	for _, rel := range relations {
		byID[rel.Object.ID] = rel
	}

	wantKinds := map[osm.RelationID]osmrepo.RelationKinds{
		500: osmrepo.RelationKinds(osmrepo.RelationBuilding),
		700: osmrepo.RelationKinds(osmrepo.RelationTranslation),
		901: osmrepo.RelationKinds(osmrepo.RelationZone),
		902: osmrepo.RelationKinds(osmrepo.RelationZone | osmrepo.RelationArea | osmrepo.RelationBuilding),
		903: osmrepo.RelationKinds(osmrepo.RelationZone),
	}
	for id, want := range wantKinds {
		rel, ok := byID[id]
		if !ok {
			t.Fatalf("relation %d missing", id)
		}
		if rel.Kinds != want {
			t.Errorf("relation %d kinds = %v, want %v", id, rel.Kinds, want)
		}
		if !rel.Object.Visible {
			t.Errorf("relation %d is not visible", id)
		}
	}

	if got := byID[901].Object.Tags.Find("name"); got != "Country" {
		t.Errorf("relation 901 name = %q, want Country", got)
	}

	for id, wantBound := range map[osm.RelationID]orb.Bound{
		901: {Min: orb.Point{1, 1}, Max: orb.Point{2, 2}},
		902: {Min: orb.Point{2, 2}, Max: orb.Point{3, 3}},
		903: {Min: orb.Point{3, 3}, Max: orb.Point{4, 4}},
	} {
		rel := byID[id]
		poly, err := repo.RelationPolygon(rel.Object)
		if err != nil {
			t.Fatalf("RelationPolygon(%d): %v", id, err)
		}
		if len(poly) != 1 || len(poly[0]) != 1 {
			t.Fatalf("relation %d polygon = %d polygons with %d rings, want 1 with 1", id, len(poly), len(poly[0]))
		}
		ring := poly[0][0]
		if !ring.Closed() || len(ring) != 5 {
			t.Errorf("relation %d outer ring is not a closed 5-point ring: %v", id, ring)
		}
		if got := ring.Bound(); got != wantBound {
			t.Errorf("relation %d bound = %v, want %v", id, got, wantBound)
		}
	}

	// RelationPolygon returns copies for zone relations too: the parse pass
	// simplifies the polygons in place and replays the cached scan.
	zonePoly, err := repo.RelationPolygon(byID[901].Object)
	if err != nil {
		t.Fatalf("RelationPolygon(901): %v", err)
	}
	zonePoly[0][0][0] = orb.Point{-100, -100}
	again, err := repo.RelationPolygon(byID[901].Object)
	if err != nil {
		t.Fatalf("second RelationPolygon(901): %v", err)
	}
	if got := again[0][0][0]; got != (orb.Point{1, 1}) {
		t.Errorf("stored zone polygon changed to %v after mutating the returned copy", got)
	}

	if _, err := repo.RelationPolygon(byID[700].Object); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("RelationPolygon(translation) error = %v, want ErrNotFound", err)
	}
}

func TestZoneSampleGridAndDedupe(t *testing.T) {
	var mu sync.Mutex
	var isInQueries, fetchQueries []string
	marginQueries := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		switch {
		case strings.Contains(req.data, "is_in("):
			isInQueries = append(isInQueries, req.data)
		case strings.Contains(req.data, "out ids"):
			marginQueries++
		case strings.Contains(req.data, "rel(id:"):
			fetchQueries = append(fetchQueries, req.data)
		}
		mu.Unlock()

		switch {
		case strings.Contains(req.data, "is_in("):
			// Both samples and the margin query report 901; only the samples
			// report 902, so the fetch list must be 901,902,903 once each.
			writeOverpass(t, w, testTimestamp, zoneIDElement(901), zoneIDElement(902))
		case strings.Contains(req.data, "out ids"):
			writeOverpass(t, w, testTimestamp, zoneIDElement(901), zoneIDElement(903))
		default:
			writeOverpass(t, w, testTimestamp)
		}
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.ZoneSampleGrid = 3 })
	if _, err := collectRelations(t, repo); err != nil {
		t.Fatalf("IterRelations: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(isInQueries) != 9 {
		t.Fatalf("got %d is_in requests, want 9", len(isInQueries))
	}
	wantIsIn := make([]string, 0, 9)
	for _, lat := range []string{"-5", "0", "5"} {
		for _, lon := range []string{"-10", "0", "10"} {
			wantIsIn = append(wantIsIn, zoneSampleQL(lat, lon))
		}
	}
	for i, want := range wantIsIn {
		if isInQueries[i] != want {
			t.Errorf("is_in request %d =\n%s\nwant\n%s", i, isInQueries[i], want)
		}
	}
	if marginQueries != 1 {
		t.Errorf("got %d margin queries, want 1", marginQueries)
	}
	if len(fetchQueries) != 1 {
		t.Fatalf("got %d id fetches, want 1", len(fetchQueries))
	}
	if want := zoneFetchQL(901, 902, 903); fetchQueries[0] != want {
		t.Errorf("fetch query =\n%s\nwant\n%s", fetchQueries[0], want)
	}
}

func TestZoneDiscoveryWithoutIDsSkipsFetch(t *testing.T) {
	var mu sync.Mutex
	var data []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		data = append(data, req.data)
		mu.Unlock()

		if strings.Contains(req.data, "out ids") {
			writeOverpass(t, w, testTimestamp)
			return
		}
		if req.data == wantRelationsQuery {
			writeOverpass(t, w, testTimestamp,
				relationElement(500,
					`{"type":"multipolygon","building":"yes","addr:housenumber":"10","addr:street":"Main Street"}`,
					memberElement("way", 501, "outer")),
				squareWay(501, 1, 1, 1),
			)
			return
		}
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.ZoneSampleGrid = 1 })
	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if got, want := relationIDs(relations), []osm.RelationID{500}; !equalRelationIDs(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, ql := range data {
		if strings.Contains(ql, "rel(id:") {
			t.Errorf("id fetch issued without discovered zones: %s", ql)
		}
	}
}

func TestExpandBBox(t *testing.T) {
	base := testBBox()
	cases := []struct {
		name   string
		in     orb.Bound
		margin float64
		want   orb.Bound
	}{
		{
			name:   "expand",
			in:     base,
			margin: 0.5,
			want:   orb.Bound{Min: orb.Point{-10.5, -5.5}, Max: orb.Point{10.5, 5.5}},
		},
		{
			name:   "zero margin",
			in:     base,
			margin: 0,
			want:   base,
		},
		{
			name:   "negative margin",
			in:     base,
			margin: -1,
			want:   base,
		},
		{
			name:   "clamped to valid ranges",
			in:     orb.Bound{Min: orb.Point{-179, -89}, Max: orb.Point{179, 89}},
			margin: 5,
			want:   orb.Bound{Min: orb.Point{-180, -90}, Max: orb.Point{180, 90}},
		},
		{
			name:   "no antimeridian wrap",
			in:     orb.Bound{Min: orb.Point{170, 70}, Max: orb.Point{180, 90}},
			margin: 5,
			want:   orb.Bound{Min: orb.Point{165, 65}, Max: orb.Point{180, 90}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := expandBBox(tc.in, tc.margin); got != tc.want {
				t.Errorf("expandBBox(%v, %v) = %v, want %v", tc.in, tc.margin, got, tc.want)
			}
		})
	}
}

func TestZoneMarginQueryExpandsBBox(t *testing.T) {
	var mu sync.Mutex
	var marginQueries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		if strings.Contains(req.data, "out ids") && !strings.Contains(req.data, "is_in(") {
			marginQueries = append(marginQueries, req.data)
		}
		mu.Unlock()
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.ZoneSampleGrid = 1
		c.ZoneMarginDegrees = 1
	})
	if _, err := collectRelations(t, repo); err != nil {
		t.Fatalf("IterRelations: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(marginQueries) != 1 {
		t.Fatalf("got %d margin queries, want 1", len(marginQueries))
	}
	want := `[out:json][timeout:180];` +
		`rel["type"~"^(boundary|multipolygon)$"]` +
		`["place"~"^(city|town|village|hamlet|isolated_dwelling|farm)$"]` +
		`(-6,-11,6,11);out ids;`
	if marginQueries[0] != want {
		t.Errorf("margin query =\n%s\nwant\n%s", marginQueries[0], want)
	}
}

func TestZoneWithMissingMemberWayIsSkipped(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		switch {
		case strings.Contains(req.data, "is_in("):
			writeOverpass(t, w, testTimestamp,
				zoneIDElement(910), zoneIDElement(911), zoneIDElement(912), zoneIDElement(913))
		case strings.Contains(req.data, "out ids"):
			writeOverpass(t, w, testTimestamp)
		case strings.Contains(req.data, "rel(id:"):
			writeOverpass(t, w, testTimestamp,
				// Missing member way: skipped, and the next relation must
				// still be yielded.
				relationElement(910,
					`{"type":"multipolygon","place":"city","name":"No Way"}`,
					memberElement("way", 999, "outer")),
				relationElement(911,
					`{"type":"multipolygon","place":"village","name":"Good"}`,
					memberElement("way", 611, "outer")),
				// No outer or inner ways at all.
				relationElement(912,
					`{"type":"multipolygon","place":"hamlet","name":"No Members"}`),
				relationElement(913,
					`{"type":"multipolygon","place":"farm","name":"Also Good"}`,
					memberElement("way", 613, "outer")),
				squareWay(611, 1, 1, 1),
				squareWay(613, 2, 2, 1),
			)
		default:
			writeOverpass(t, w, testTimestamp)
		}
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.ZoneSampleGrid = 1
		c.ZoneMarginDegrees = -1
		c.Logger = logger
	})

	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if got, want := relationIDs(relations), []osm.RelationID{911, 913}; !equalRelationIDs(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}
	for _, rel := range relations {
		poly, err := repo.RelationPolygon(rel.Object)
		if err != nil || len(poly) != 1 {
			t.Errorf("RelationPolygon(%d) = %v, %v; want a polygon", rel.Object.ID, poly, err)
		}
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "missing member way") {
		t.Errorf("missing missing-member-way warning:\n%s", logs)
	}
	if !strings.Contains(logs, "without outer or inner ways") {
		t.Errorf("missing no-ring-ways warning:\n%s", logs)
	}
}

func TestZoneSampleUnsupportedAreaFilter(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	var mu sync.Mutex
	isInCalls, marginCalls := 0, 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		switch {
		case strings.Contains(req.data, "is_in("):
			isInCalls++
		case strings.Contains(req.data, "out ids"):
			marginCalls++
		}
		mu.Unlock()

		switch {
		case strings.Contains(req.data, "is_in("):
			http.Error(w, `Error: line 4: parse error: Unknown type "area._"`, http.StatusBadRequest)
		case strings.Contains(req.data, "out ids"):
			writeOverpass(t, w, testTimestamp, zoneIDElement(901))
		case strings.Contains(req.data, "rel(id:"):
			writeOverpass(t, w, testTimestamp,
				relationElement(901,
					`{"type":"boundary","boundary":"administrative","admin_level":"4","name":"Region"}`,
					memberElement("way", 601, "outer")),
				squareWay(601, 1, 1, 1),
			)
		default:
			writeOverpass(t, w, testTimestamp)
		}
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		// A larger grid proves the fallback stops sampling after the first
		// rejection instead of retrying every point.
		c.ZoneSampleGrid = 3
		c.ZoneMarginDegrees = -1
		c.Logger = logger
	})

	relations, err := collectRelations(t, repo)
	if err != nil {
		t.Fatalf("IterRelations: %v", err)
	}
	if got, want := relationIDs(relations), []osm.RelationID{901}; !equalRelationIDs(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}
	if _, err := repo.RelationPolygon(relations[0].Object); err != nil {
		t.Errorf("RelationPolygon(901): %v", err)
	}

	mu.Lock()
	if isInCalls != 1 {
		t.Errorf("got %d is_in requests, want 1 before the fallback", isInCalls)
	}
	if marginCalls != 1 {
		t.Errorf("got %d margin queries, want 1", marginCalls)
	}
	mu.Unlock()

	if logs := logBuf.String(); !strings.Contains(logs, "not supported") {
		t.Errorf("missing unsupported area filter warning:\n%s", logs)
	}
}

func TestZoneSampleErrorFailsScan(t *testing.T) {
	var mu sync.Mutex
	requests, marginCalls := 0, 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests++
		if strings.Contains(req.data, "out ids") && !strings.Contains(req.data, "is_in(") {
			marginCalls++
		}
		mu.Unlock()

		if strings.Contains(req.data, "is_in(") {
			http.Error(w, "boom", http.StatusBadRequest)
			return
		}
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.ZoneSampleGrid = 1
		c.ZoneMarginDegrees = -1
	})

	for i := 0; i < 2; i++ {
		_, err := collectRelations(t, repo)
		if err == nil || !strings.Contains(err.Error(), "discover zones") {
			t.Fatalf("call %d: error = %v, want a zone discovery error", i+1, err)
		}
		if !strings.Contains(err.Error(), "boom") {
			t.Errorf("call %d: error = %v, want the HTTP error body", i+1, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if marginCalls != 0 {
		t.Errorf("got %d margin queries, want none after a fatal sample error", marginCalls)
	}
	if requests != 2 {
		t.Errorf("got %d requests, want 2 (the failed scan is cached and replayed)", requests)
	}
}

func TestZoneDiscoveryTimestampChange(t *testing.T) {
	const otherTimestamp = "2026-02-03T04:05:06Z"

	cases := []struct {
		name     string
		failOn   func(string) bool
		requests int
	}{
		// The first response pins the snapshot, so a "main" change can only
		// be observed by a later request; sample, margin and fetch each
		// follow the already-pinned main query.
		{
			name:     "sample",
			failOn:   func(ql string) bool { return strings.Contains(ql, "is_in(") },
			requests: 2,
		},
		{
			name: "margin",
			failOn: func(ql string) bool {
				return strings.Contains(ql, "out ids") && !strings.Contains(ql, "is_in(")
			},
			requests: 3,
		},
		{
			name:     "fetch",
			failOn:   func(ql string) bool { return strings.Contains(ql, "rel(id:") },
			requests: 4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			requests := 0

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req := capturePost(t, r)
				mu.Lock()
				requests++
				mu.Unlock()

				ts := testTimestamp
				if tc.failOn(req.data) {
					ts = otherTimestamp
				}
				switch {
				case strings.Contains(req.data, "is_in("), strings.Contains(req.data, "out ids"):
					writeOverpass(t, w, ts, zoneIDElement(901))
				default:
					writeOverpass(t, w, ts)
				}
			}))
			defer srv.Close()

			repo := newTestRepository(t, srv.URL, func(c *Config) {
				c.ZoneSampleGrid = 1
				c.ZoneMarginDegrees = -1
			})

			_, err := collectRelations(t, repo)
			if err == nil || !strings.Contains(err.Error(), "timestamp changed") {
				t.Fatalf("error = %v, want a timestamp change error", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if requests != tc.requests {
				t.Errorf("got %d requests, want %d", requests, tc.requests)
			}
		})
	}
}

func TestZoneScanTimestampChangeAgainstEarlierStream(t *testing.T) {
	const otherTimestamp = "2026-02-03T04:05:06Z"

	var mu sync.Mutex
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		mu.Lock()
		requests++
		mu.Unlock()

		if strings.Contains(req.data, `node["addr:housenumber"]`) {
			// An earlier stream pins the repository to this snapshot.
			writeOverpass(t, w, otherTimestamp)
			return
		}
		writeOverpass(t, w, testTimestamp)
	}))
	defer srv.Close()

	repo := newTestRepository(t, srv.URL, func(c *Config) {
		c.ZoneSampleGrid = 1
		c.ZoneMarginDegrees = -1
	})

	if _, err := collectNodes(t, repo); err != nil {
		t.Fatalf("IterAddressNodes: %v", err)
	}
	_, err := collectRelations(t, repo)
	if err == nil || !strings.Contains(err.Error(), "timestamp changed") {
		t.Fatalf("error = %v, want a timestamp change error from the main relation query", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if requests != 2 {
		t.Errorf("got %d requests, want the address query and the failing main relation query", requests)
	}
}

func TestZoneConfigDefaultsAndClamping(t *testing.T) {
	cases := []struct {
		grid       int
		margin     float64
		wantGrid   int
		wantMargin float64
	}{
		{0, 0, DefaultZoneSampleGrid, DefaultZoneMarginDegrees},
		{1, -1, 1, 0},
		{99, 99, MaxZoneSampleGrid, MaxZoneMarginDegrees},
		// A negative grid selects the default, matching the other zero-or-
		// negative config fields; the margin has an explicit disable value.
		{-3, 1.25, DefaultZoneSampleGrid, 1.25},
		{2, 0.1, 2, 0.1},
	}

	for _, tc := range cases {
		repo, err := New(Config{
			URL:               "http://example.com/interpreter",
			BBox:              testBBox(),
			ZoneSampleGrid:    tc.grid,
			ZoneMarginDegrees: tc.margin,
		})
		if err != nil {
			t.Fatalf("New(grid=%d, margin=%v): %v", tc.grid, tc.margin, err)
		}
		if repo.zoneGrid != tc.wantGrid {
			t.Errorf("grid %d: stored %d, want %d", tc.grid, repo.zoneGrid, tc.wantGrid)
		}
		if repo.zoneMargin != tc.wantMargin {
			t.Errorf("margin %v: stored %v, want %v", tc.margin, repo.zoneMargin, tc.wantMargin)
		}
		_ = repo.Close()
	}

	for _, margin := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		cfg := Config{URL: "http://example.com/interpreter", BBox: testBBox(), ZoneMarginDegrees: margin}
		if _, err := New(cfg); err == nil {
			t.Errorf("margin %v: New succeeded, want a validation error", margin)
		}
	}
}

func TestSamplePoints(t *testing.T) {
	b := testBBox()

	if got, want := samplePoints(b, 1), []orb.Point{{0, 0}}; len(got) != 1 || got[0] != want[0] {
		t.Errorf("1x1 grid = %v, want %v", got, want)
	}

	want2 := []orb.Point{
		{-10, -5}, {10, -5},
		{-10, 5}, {10, 5},
	}
	if got := samplePoints(b, 2); !equalPoints(got, want2) {
		t.Errorf("2x2 grid = %v, want %v", got, want2)
	}

	want3 := []orb.Point{
		{-10, -5}, {0, -5}, {10, -5},
		{-10, 0}, {0, 0}, {10, 0},
		{-10, 5}, {0, 5}, {10, 5},
	}
	if got := samplePoints(b, 3); !equalPoints(got, want3) {
		t.Errorf("3x3 grid = %v, want %v", got, want3)
	}

	if got := len(samplePoints(b, 0)); got != 1 {
		t.Errorf("0-clamped grid has %d points, want 1", got)
	}
	if got := len(samplePoints(b, 9)); got != MaxZoneSampleGrid*MaxZoneSampleGrid {
		t.Errorf("9-clamped grid has %d points, want %d", got, MaxZoneSampleGrid*MaxZoneSampleGrid)
	}
}

func equalPoints(a, b []orb.Point) bool {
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
