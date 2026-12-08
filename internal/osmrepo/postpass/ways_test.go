package postpass

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/wkb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// lockedBuffer collects log output written from the iterator's goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newWayRepository(t *testing.T, serverURL string, mutate func(*Config)) (*Repository, *lockedBuffer) {
	t.Helper()
	logs := new(lockedBuffer)
	repo := newTestRepository(t, serverURL, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(logs, nil))
		if mutate != nil {
			mutate(c)
		}
	})
	return repo, logs
}

// wayQueryLog records the SQL of every way request, grouped by query kind.
type wayQueryLog struct {
	mu     sync.Mutex
	byKind map[string][]string
	pages  map[string]int
}

func newWayQueryLog() *wayQueryLog {
	return &wayQueryLog{byKind: make(map[string][]string), pages: make(map[string]int)}
}

func (l *wayQueryLog) record(kind, sql string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byKind[kind] = append(l.byKind[kind], sql)
	l.pages[kind]++
	return l.pages[kind]
}

func (l *wayQueryLog) queries(kind string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.byKind[kind])
}

// wayQueryKind classifies a way query by the table it reads. The GetWay
// lookup joins both tables, so it is checked first.
func wayQueryKind(sql string) string {
	switch {
	case strings.Contains(sql, "LEFT JOIN postpass_line"):
		return "lookup"
	case strings.Contains(sql, "FROM postpass_line"):
		return "line"
	case strings.Contains(sql, "FROM postpass_polygon"):
		return "polygon"
	default:
		return "other"
	}
}

// serveWays starts a Postpass endpoint that answers every request with the rows
// respond returns for its query kind and 1-based page number.
func serveWays(t *testing.T, respond func(kind string, page int, sql string) []string) (*httptest.Server, *wayQueryLog) {
	t.Helper()
	log := newWayQueryLog()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		kind := wayQueryKind(req.data)
		page := log.record(kind, req.data)
		writePostpass(t, w, testTimestamp, respond(kind, page, req.data)...)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

// wayRowJSON builds one Postpass way row. fields overrides or adds columns.
func wayRowJSON(t *testing.T, id int64, nodeIDs []int64, tags map[string]string, fields map[string]any) string {
	t.Helper()
	row := map[string]any{
		"id":       id,
		"node_ids": nodeIDs,
		"tags":     tags,
	}
	for key, value := range fields {
		row[key] = value
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal way row: %v", err)
	}
	return string(data)
}

// encodeWKBBase64 renders geom the way Postpass does.
func encodeWKBBase64(t *testing.T, geom orb.Geometry) string {
	t.Helper()
	data, err := wkb.Marshal(geom)
	if err != nil {
		t.Fatalf("marshal wkb: %v", err)
	}
	return base64.StdEncoding.EncodeToString(data)
}

func iterWayRow(t *testing.T, id int64, nodeIDs []int64, tags map[string]string, geom orb.Geometry) string {
	t.Helper()
	return wayRowJSON(t, id, nodeIDs, tags, map[string]any{"geom": encodeWKBBase64(t, geom)})
}

func wayIDs(ways []*osm.Way) []osm.WayID {
	ids := make([]osm.WayID, len(ways))
	for i, way := range ways {
		ids[i] = way.ID
	}
	return ids
}

func collectWays(t *testing.T, repo *Repository) []*osm.Way {
	t.Helper()
	var ways []*osm.Way
	for way, err := range repo.IterWays() {
		if err != nil {
			t.Fatalf("IterWays: %v", err)
		}
		if way == nil {
			t.Fatal("IterWays yielded a nil way without an error")
		}
		ways = append(ways, way)
	}
	return ways
}

func TestIterWaysLine(t *testing.T) {
	lineGeom := orb.LineString{{1.5, 2.5}, {3.5, 4.5}, {5.5, 6.5}}
	srv, queries := serveWays(t, func(kind string, page int, sql string) []string {
		switch kind {
		case "line":
			if page > 1 {
				return nil
			}
			return []string{iterWayRow(t, 10, []int64{101, 102, 103},
				map[string]string{"highway": "residential", "name": "Main Street"}, lineGeom)}
		case "polygon":
			return nil
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo := newTestRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)

	if len(ways) != 1 {
		t.Fatalf("got %d ways, want 1", len(ways))
	}
	way := ways[0]
	if way.ID != 10 {
		t.Errorf("way ID = %d, want 10", way.ID)
	}
	if !way.Visible {
		t.Error("way is not visible")
	}
	if got := way.Tags.Find("highway"); got != "residential" {
		t.Errorf("highway = %q, want residential", got)
	}
	if got := way.Tags.Find("name"); got != "Main Street" {
		t.Errorf("name = %q, want Main Street", got)
	}
	wantNodes := osm.WayNodes{
		{ID: 101, Lon: 1.5, Lat: 2.5},
		{ID: 102, Lon: 3.5, Lat: 4.5},
		{ID: 103, Lon: 5.5, Lat: 6.5},
	}
	if !slices.Equal(way.Nodes, wantNodes) {
		t.Errorf("nodes = %v, want %v", way.Nodes, wantNodes)
	}

	lineQueries := queries.queries("line")
	if len(lineQueries) != 1 {
		t.Fatalf("got %d line queries, want 1", len(lineQueries))
	}
	for _, want := range []string{
		"FROM postpass_line l",
		"JOIN planet_osm_ways w ON w.id = l.osm_id",
		"w.nodes AS node_ids",
		"l.osm_type = 'W'",
		"w.tags->>'highway' IN ('motorway','trunk','primary','secondary','tertiary','residential','unclassified')",
		"w.tags ? 'building'",
		"l.geom && ST_MakeEnvelope(-10,-5,10,5,4326)",
		"ST_Intersects(l.geom, ST_MakeEnvelope(-10,-5,10,5,4326))",
		"osm_id > 0",
		"ORDER BY l.osm_id",
		"LIMIT 1000",
	} {
		if !strings.Contains(lineQueries[0], want) {
			t.Errorf("line query missing %q:\n%s", want, lineQueries[0])
		}
	}

	polyQueries := queries.queries("polygon")
	if len(polyQueries) != 1 {
		t.Fatalf("got %d polygon queries, want 1", len(polyQueries))
	}
	for _, want := range []string{
		"FROM postpass_polygon p",
		"p.osm_type = 'W'",
		"w.tags ? 'building'",
		"p.geom && ST_MakeEnvelope(-10,-5,10,5,4326)",
		"ST_Intersects(p.geom, ST_MakeEnvelope(-10,-5,10,5,4326))",
		"p.osm_id > 0",
		"ORDER BY p.osm_id",
		"LIMIT 1000",
	} {
		if !strings.Contains(polyQueries[0], want) {
			t.Errorf("polygon query missing %q:\n%s", want, polyQueries[0])
		}
	}
}

func TestIterWaysPolygonBuilding(t *testing.T) {
	// Closed rings keep every vertex, including the repeated closing one.
	exactRing := orb.Polygon{{{10, 10}, {11, 10}, {11, 11}, {10, 11}, {10, 10}}}
	shortRing := orb.Polygon{{{20, 20}, {21, 20}, {21, 21}, {20, 20}}}

	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		switch kind {
		case "line":
			return nil
		case "polygon":
			if page > 1 {
				return nil
			}
			return []string{
				iterWayRow(t, 20, []int64{201, 202, 203, 204, 205},
					map[string]string{"building": "yes", "addr:housenumber": "1", "addr:street": "A"}, exactRing),
				iterWayRow(t, 22, []int64{221, 222},
					map[string]string{"building": "house", "addr:housenumber": "2", "addr:street": "A"}, shortRing),
			}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, logs := newWayRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if got, want := wayIDs(ways), []osm.WayID{20, 22}; !slices.Equal(got, want) {
		t.Fatalf("way ids = %v, want %v", got, want)
	}

	wantExact := osm.WayNodes{
		{ID: 201, Lon: 10, Lat: 10},
		{ID: 202, Lon: 11, Lat: 10},
		{ID: 203, Lon: 11, Lat: 11},
		{ID: 204, Lon: 10, Lat: 11},
		{ID: 205, Lon: 10, Lat: 10},
	}
	if !slices.Equal(ways[0].Nodes, wantExact) {
		t.Errorf("exact building nodes = %v, want %v", ways[0].Nodes, wantExact)
	}

	wantShort := osm.WayNodes{
		{Lon: 20, Lat: 20},
		{Lon: 21, Lat: 20},
		{Lon: 21, Lat: 21},
		{Lon: 20, Lat: 20},
	}
	if !slices.Equal(ways[1].Nodes, wantShort) {
		t.Errorf("mismatched building nodes = %v, want zero ids and ring coordinates %v", ways[1].Nodes, wantShort)
	}
	if !strings.Contains(logs.String(), "id=22") {
		t.Errorf("no warning for the mismatched building way:\n%s", logs.String())
	}
}

func TestIterWaysMergeOrder(t *testing.T) {
	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "line":
			return []string{
				iterWayRow(t, 1, []int64{11, 12}, map[string]string{"highway": "primary"},
					orb.LineString{{0, 0}, {0.5, 0.5}}),
				iterWayRow(t, 3, []int64{31, 32}, map[string]string{"highway": "tertiary"},
					orb.LineString{{1, 1}, {1.5, 1.5}}),
			}
		case "polygon":
			return []string{
				iterWayRow(t, 2, []int64{21, 22, 23, 21}, map[string]string{"building": "yes"},
					orb.Polygon{{{2, 2}, {3, 2}, {3, 3}, {2, 2}}}),
				iterWayRow(t, 4, []int64{41, 42, 43, 41}, map[string]string{"building": "yes"},
					orb.Polygon{{{4, 4}, {5, 4}, {5, 5}, {4, 4}}}),
			}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo := newTestRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if got, want := wayIDs(ways), []osm.WayID{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Errorf("way ids = %v, want merged ascending order %v", got, want)
	}
}

func TestIterWaysDuplicateID(t *testing.T) {
	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "line":
			return []string{iterWayRow(t, 7, []int64{71, 72}, map[string]string{"highway": "residential"},
				orb.LineString{{0, 0}, {0.5, 0.5}})}
		case "polygon":
			return []string{iterWayRow(t, 7, []int64{71, 72, 71}, map[string]string{"building": "yes"},
				orb.Polygon{{{0, 0}, {1, 0}, {0, 0}}})}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo := newTestRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if len(ways) != 1 {
		t.Fatalf("got %d ways, want the duplicate id yielded once", len(ways))
	}
	if ways[0].ID != 7 || ways[0].Tags.Find("highway") != "residential" {
		t.Errorf("way = id %d tags %v, want the line variant of id 7", ways[0].ID, ways[0].Tags)
	}
}

func TestIterWaysPagination(t *testing.T) {
	srv, queries := serveWays(t, func(kind string, page int, sql string) []string {
		switch kind {
		case "line":
			switch page {
			case 1:
				return []string{
					iterWayRow(t, 1, []int64{11, 12}, map[string]string{"highway": "primary"},
						orb.LineString{{0, 0}, {0.5, 0.5}}),
					iterWayRow(t, 2, []int64{21, 22}, map[string]string{"highway": "secondary"},
						orb.LineString{{1, 1}, {1.5, 1.5}}),
				}
			case 2:
				return []string{
					iterWayRow(t, 9, []int64{91, 92}, map[string]string{"highway": "tertiary"},
						orb.LineString{{2, 2}, {2.5, 2.5}}),
				}
			default:
				t.Errorf("unexpected line page %d", page)
				return nil
			}
		case "polygon":
			return nil
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.PageSize = 2 })
	ways := collectWays(t, repo)
	if got, want := wayIDs(ways), []osm.WayID{1, 2, 9}; !slices.Equal(got, want) {
		t.Errorf("way ids = %v, want %v", got, want)
	}

	lineQueries := queries.queries("line")
	if len(lineQueries) != 2 {
		t.Fatalf("got %d line queries, want 2", len(lineQueries))
	}
	if !strings.Contains(lineQueries[0], "osm_id > 0") {
		t.Errorf("first query has no initial keyset:\n%s", lineQueries[0])
	}
	if !strings.Contains(lineQueries[1], "osm_id > 2") {
		t.Errorf("second query does not continue after the last id of page 1:\n%s", lineQueries[1])
	}
	if !strings.Contains(lineQueries[1], "LIMIT 2") {
		t.Errorf("second query has no page limit:\n%s", lineQueries[1])
	}
}

func TestIterWaysSkipsMismatchedHighway(t *testing.T) {
	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "line":
			return []string{
				iterWayRow(t, 1, []int64{11, 12}, map[string]string{"highway": "primary"},
					orb.LineString{{0, 0}, {0.5, 0.5}, {1, 1}}),
				iterWayRow(t, 2, []int64{21, 22}, map[string]string{"highway": "residential"},
					orb.LineString{{2, 2}, {2.5, 2.5}}),
			}
		case "polygon":
			return nil
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, logs := newWayRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if got, want := wayIDs(ways), []osm.WayID{2}; !slices.Equal(got, want) {
		t.Errorf("way ids = %v, want %v (the mismatched highway must be skipped, not abort)", got, want)
	}
	logText := logs.String()
	if !strings.Contains(logText, "id=1") || !strings.Contains(logText, "3 vertices") {
		t.Errorf("no warning for the mismatched highway:\n%s", logText)
	}
}

func TestIterWaysSkipsMalformedBuilding(t *testing.T) {
	goodRing := orb.Polygon{{{3, 3}, {4, 3}, {4, 4}, {3, 3}}}
	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "line":
			return nil
		case "polygon":
			return []string{
				wayRowJSON(t, 1, []int64{11, 12, 13, 11},
					map[string]string{"building": "yes"}, map[string]any{"geom": "%%% not base64 %%%"}),
				wayRowJSON(t, 2, []int64{21, 22, 23, 21},
					map[string]string{"building": "yes"},
					map[string]any{"geom": base64.StdEncoding.EncodeToString([]byte("not wkb at all"))}),
				iterWayRow(t, 3, []int64{31, 32, 33, 31},
					map[string]string{"building": "yes"}, goodRing),
			}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, logs := newWayRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if got, want := wayIDs(ways), []osm.WayID{3}; !slices.Equal(got, want) {
		t.Errorf("way ids = %v, want %v (malformed ways must be skipped, not abort)", got, want)
	}
	logText := logs.String()
	if !strings.Contains(logText, "id=1") || !strings.Contains(logText, "id=2") {
		t.Errorf("missing warnings for the malformed buildings:\n%s", logText)
	}
}

func TestIterWaysMultiComponentPolicy(t *testing.T) {
	// A building may be split into several polygons; the first one is used.
	multiPolygon := orb.MultiPolygon{
		{{{10, 10}, {11, 10}, {11, 11}, {10, 11}, {10, 10}}},
		{{{20, 20}, {21, 20}, {21, 21}, {20, 20}}},
	}
	multiLine := orb.MultiLineString{
		{{0, 0}, {1, 1}},
		{{2, 2}, {3, 3}},
	}

	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "line":
			return []string{
				iterWayRow(t, 29, []int64{291, 292, 293, 294}, map[string]string{"highway": "residential"}, multiLine),
			}
		case "polygon":
			return []string{
				iterWayRow(t, 30, []int64{301, 302, 303, 304, 305}, map[string]string{"building": "yes"}, multiPolygon),
			}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, logs := newWayRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if got, want := wayIDs(ways), []osm.WayID{30}; !slices.Equal(got, want) {
		t.Fatalf("way ids = %v, want %v", got, want)
	}
	wantNodes := osm.WayNodes{
		{ID: 301, Lon: 10, Lat: 10},
		{ID: 302, Lon: 11, Lat: 10},
		{ID: 303, Lon: 11, Lat: 11},
		{ID: 304, Lon: 10, Lat: 11},
		{ID: 305, Lon: 10, Lat: 10},
	}
	if !slices.Equal(ways[0].Nodes, wantNodes) {
		t.Errorf("nodes = %v, want first polygon ring %v", ways[0].Nodes, wantNodes)
	}
	logText := logs.String()
	if !strings.Contains(logText, "id=29") || !strings.Contains(logText, "2 components") {
		t.Errorf("missing warning for the multi-line highway:\n%s", logText)
	}
	if !strings.Contains(logText, "id=30") || !strings.Contains(logText, "first polygon") {
		t.Errorf("missing warning for the multi-part building:\n%s", logText)
	}
}

func TestIterWaysPostgresNodeIDs(t *testing.T) {
	srv, _ := serveWays(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "line":
			return []string{wayRowJSON(t, 5, nil, map[string]string{"highway": "residential"}, map[string]any{
				"node_ids": "{501,502}",
				"geom":     encodeWKBBase64(t, orb.LineString{{0, 0}, {1, 1}}),
			})}
		case "polygon":
			return nil
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo := newTestRepository(t, srv.URL, nil)
	ways := collectWays(t, repo)
	if len(ways) != 1 {
		t.Fatalf("got %d ways, want 1", len(ways))
	}
	if got, want := ways[0].Nodes[0].ID, osm.NodeID(501); got != want {
		t.Errorf("first node id = %d, want %d", got, want)
	}
	if got, want := ways[0].Nodes[1].ID, osm.NodeID(502); got != want {
		t.Errorf("second node id = %d, want %d", got, want)
	}
}

func TestGetWay(t *testing.T) {
	lineGeom := orb.LineString{{1, 2}, {3, 4}}
	polyRing := orb.Polygon{{{10, 10}, {11, 10}, {11, 11}, {10, 10}}}
	bothLine := orb.LineString{{5, 5}, {6, 6}}
	bothPoly := orb.Polygon{{{7, 7}, {8, 7}, {8, 8}, {7, 7}}}

	srv, queries := serveWays(t, func(kind string, page int, sql string) []string {
		if kind != "lookup" {
			t.Errorf("unexpected %s query for GetWay", kind)
			return nil
		}
		switch {
		case strings.Contains(sql, "w.id = 42"):
			return []string{wayRowJSON(t, 42, []int64{421, 422}, map[string]string{"highway": "service"},
				map[string]any{"line_geom": encodeWKBBase64(t, lineGeom)})}
		case strings.Contains(sql, "w.id = 43"):
			return []string{wayRowJSON(t, 43, []int64{431, 432, 433, 431}, map[string]string{"building": "yes"},
				map[string]any{"poly_geom": encodeWKBBase64(t, polyRing)})}
		case strings.Contains(sql, "w.id = 44"):
			return []string{wayRowJSON(t, 44, []int64{441}, map[string]string{"building": "yes"}, nil)}
		case strings.Contains(sql, "w.id = 45"):
			return []string{wayRowJSON(t, 45, []int64{451, 452}, map[string]string{"building": "yes"},
				map[string]any{
					"line_geom": encodeWKBBase64(t, bothLine),
					"poly_geom": encodeWKBBase64(t, bothPoly),
				})}
		case strings.Contains(sql, "w.id = 99"):
			return nil
		default:
			t.Errorf("unexpected lookup query:\n%s", sql)
			return nil
		}
	})

	repo := newTestRepository(t, srv.URL, nil)

	way, err := repo.GetWay(42)
	if err != nil {
		t.Fatalf("GetWay(42): %v", err)
	}
	wantLine := osm.WayNodes{{ID: 421, Lon: 1, Lat: 2}, {ID: 422, Lon: 3, Lat: 4}}
	if way.ID != 42 || !slices.Equal(way.Nodes, wantLine) {
		t.Errorf("GetWay(42) = id %d nodes %v, want id 42 nodes %v", way.ID, way.Nodes, wantLine)
	}

	way, err = repo.GetWay(43)
	if err != nil {
		t.Fatalf("GetWay(43): %v", err)
	}
	wantRing := osm.WayNodes{
		{ID: 431, Lon: 10, Lat: 10},
		{ID: 432, Lon: 11, Lat: 10},
		{ID: 433, Lon: 11, Lat: 11},
		{ID: 431, Lon: 10, Lat: 10},
	}
	if way.ID != 43 || !slices.Equal(way.Nodes, wantRing) {
		t.Errorf("GetWay(43) = id %d nodes %v, want polygon ring %v", way.ID, way.Nodes, wantRing)
	}

	way, err = repo.GetWay(45)
	if err != nil {
		t.Fatalf("GetWay(45): %v", err)
	}
	if len(way.Nodes) != len(bothLine) || way.Nodes[0].Lon != 5 || way.Nodes[0].Lat != 5 {
		t.Errorf("GetWay(45) nodes = %v, want the line geometry to be preferred", way.Nodes)
	}

	if _, err := repo.GetWay(44); err == nil {
		t.Error("GetWay(44) succeeded, want an error for a way without geometry")
	} else if errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("GetWay(44) error = %v, want a geometry error, not ErrNotFound", err)
	}

	if _, err := repo.GetWay(99); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("GetWay(99) error = %v, want osmrepo.ErrNotFound", err)
	}

	lookupQueries := queries.queries("lookup")
	if len(lookupQueries) != 5 {
		t.Fatalf("got %d lookup queries, want 5", len(lookupQueries))
	}
	first := lookupQueries[0]
	for _, want := range []string{
		"w.nodes AS node_ids",
		"LEFT JOIN postpass_line l",
		"LEFT JOIN postpass_polygon p",
		"w.id = 42",
		"LIMIT 1",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("lookup query missing %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "ST_MakeEnvelope") {
		t.Errorf("GetWay query unexpectedly has a bbox:\n%s", first)
	}
}

func TestDecodeNodeIDs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []int64
		bad  bool
	}{
		{name: "json numbers", raw: `[1,2,3]`, want: []int64{1, 2, 3}},
		{name: "json strings", raw: `["4",5]`, want: []int64{4, 5}},
		{name: "postgres literal", raw: `"{10,20,30}"`, want: []int64{10, 20, 30}},
		{name: "postgres quoted literal", raw: `"{ 10, \"20\" }"`, want: []int64{10, 20}},
		{name: "postgres empty", raw: `"{}"`, want: nil},
		{name: "empty array", raw: `[]`, want: []int64{}},
		{name: "null", raw: `null`, want: nil},
		{name: "missing", raw: ``, want: nil},
		{name: "bad literal", raw: `"{1,x}"`, bad: true},
		{name: "bad json", raw: `{"a":1}`, bad: true},
		{name: "bad element", raw: `[1,{}]`, bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeNodeIDs(json.RawMessage(tc.raw))
			if tc.bad {
				if err == nil {
					t.Fatalf("decodeNodeIDs(%s) = %v, want an error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeNodeIDs(%s): %v", tc.raw, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("decodeNodeIDs(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestConfigLoggerDefault(t *testing.T) {
	repo, err := New(Config{BBox: testBBox()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = repo.Close() }()

	if repo.logger == nil {
		t.Fatal("logger is nil, want slog.Default()")
	}
	if want := slog.Default(); repo.logger != want {
		t.Errorf("logger = %v, want slog.Default()", repo.logger)
	}
}

func TestWayQueryKind(t *testing.T) {
	cases := map[string]string{
		"SELECT ... FROM postpass_line l JOIN planet_osm_ways w":    "line",
		"SELECT ... FROM postpass_polygon p JOIN planet_osm_ways w": "polygon",
		"FROM planet_osm_ways w LEFT JOIN postpass_line l ON ...":   "lookup",
		"FROM postpass_point": "other",
	}
	for sql, want := range cases {
		if got := wayQueryKind(sql); got != want {
			t.Errorf("wayQueryKind(%q) = %q, want %q", sql, got, want)
		}
	}
}

func TestIterWaysHTTPErrorIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, "syntax error")
	}))
	t.Cleanup(srv.Close)

	repo := newTestRepository(t, srv.URL, func(c *Config) { c.MaxRetries = 1 })
	var gotErr error
	for way, err := range repo.IterWays() {
		if way != nil {
			t.Errorf("yielded %v with an error", way)
		}
		gotErr = err
		break
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "400") {
		t.Errorf("error = %v, want the HTTP status", gotErr)
	}
}
