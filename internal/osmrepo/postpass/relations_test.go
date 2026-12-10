package postpass

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// relationQueryLog records the SQL of every relation request, grouped by query
// kind and counted per kind so a fake endpoint can answer page by page.
type relationQueryLog struct {
	mu     sync.Mutex
	byKind map[string][]string
	pages  map[string]int
}

func newRelationQueryLog() *relationQueryLog {
	return &relationQueryLog{byKind: make(map[string][]string), pages: make(map[string]int)}
}

func (l *relationQueryLog) record(kind, sql string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byKind[kind] = append(l.byKind[kind], sql)
	l.pages[kind]++
	return l.pages[kind]
}

func (l *relationQueryLog) queries(kind string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.byKind[kind])
}

// relationQueryKind classifies a Postpass query by the stream it belongs to.
// The relation geometry and zone queries read the same table and differ in
// their category filters: only the geometry stream selects landuse areas, so
// the landuse filter separates the two. Ways read the same table with a
// different osm_type.
func relationQueryKind(sql string) string {
	switch {
	case strings.Contains(sql, "FROM planet_osm_rels"):
		return "localization"
	case strings.Contains(sql, "FROM postpass_polygon p") && strings.Contains(sql, "p.osm_type = 'R'"):
		if strings.Contains(sql, "p.tags->>'landuse'") {
			return "geometry"
		}
		return "zone"
	case strings.Contains(sql, "FROM postpass_point"):
		return "node"
	case strings.Contains(sql, "postpass_line") || strings.Contains(sql, "postpass_polygon"):
		return "way"
	default:
		return "other"
	}
}

// serveRelations starts a Postpass endpoint that answers every request with the
// rows respond returns for its query kind and 1-based page number.
func serveRelations(t *testing.T, respond func(kind string, page int, sql string) []string) (*httptest.Server, *relationQueryLog) {
	t.Helper()
	log := newRelationQueryLog()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := capturePost(t, r)
		kind := relationQueryKind(req.data)
		page := log.record(kind, req.data)
		writePostpass(t, w, testTimestamp, respond(kind, page, req.data)...)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

func newRelationRepository(t *testing.T, serverURL string, mutate func(*Config)) (*Repository, *lockedBuffer) {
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

// relationRowJSON builds one Postpass relation row. fields overrides or adds
// columns; a nil map leaves the row with only id and tags.
func relationRowJSON(t *testing.T, id int64, tags map[string]string, fields map[string]any) string {
	t.Helper()
	row := map[string]any{
		"id":   id,
		"tags": tags,
	}
	for key, value := range fields {
		row[key] = value
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal relation row: %v", err)
	}
	return string(data)
}

// geometryRelationRow builds a geometry-stream row with WKB-encoded geom.
func geometryRelationRow(t *testing.T, id int64, tags map[string]string, geom orb.Geometry) string {
	t.Helper()
	return relationRowJSON(t, id, tags, map[string]any{"geom": encodeWKBBase64(t, geom)})
}

// localizationRelationRow builds a planet_osm_rels row: id and tags only.
func localizationRelationRow(t *testing.T, id int64, tags map[string]string) string {
	t.Helper()
	return relationRowJSON(t, id, tags, nil)
}

func relationIDs(rels []osmrepo.Relation) []osm.RelationID {
	ids := make([]osm.RelationID, len(rels))
	for i, rel := range rels {
		ids[i] = rel.Object.ID
	}
	return ids
}

func collectRelations(t *testing.T, repo *Repository) []osmrepo.Relation {
	t.Helper()
	var rels []osmrepo.Relation
	for rel, err := range repo.IterRelations() {
		if err != nil {
			t.Fatalf("IterRelations: %v", err)
		}
		if rel.Object == nil {
			t.Fatal("IterRelations yielded a nil relation without an error")
		}
		rels = append(rels, rel)
	}
	return rels
}

func collectZones(t *testing.T, repo *Repository) []osmrepo.Zone {
	t.Helper()
	var zones []osmrepo.Zone
	for zone, err := range repo.IterZones() {
		if err != nil {
			t.Fatalf("IterZones: %v", err)
		}
		zones = append(zones, zone)
	}
	return zones
}

func zoneIDs(zones []osmrepo.Zone) []int64 {
	ids := make([]int64, len(zones))
	for i, zone := range zones {
		ids[i] = zone.ID
	}
	return ids
}

func testRelationPolygon() orb.MultiPolygon {
	return orb.MultiPolygon{
		{{{1, 1}, {2, 1}, {2, 2}, {1, 1}}},
	}
}

func TestIterRelationsGeometryAndLocalization(t *testing.T) {
	poly := testRelationPolygon()
	// Postpass strips the relation type from postpass_polygon tags, so the
	// geometry row deliberately has none. The geometry stream only serves
	// buildings and areas now.
	geometryRow := geometryRelationRow(t, 2, map[string]string{
		"landuse": "quarry",
		"name":    "Test Quarry",
	}, poly)
	localizationRow := localizationRelationRow(t, 1, map[string]string{
		"type":    "associatedStreet",
		"name":    "Main Street",
		"name:ru": "Главная улица",
	})

	srv, queries := serveRelations(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "geometry":
			return []string{geometryRow}
		case "localization":
			return []string{localizationRow}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{1, 2}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}

	localized := rels[0]
	if got, want := localized.Object.Tags.Find("type"), "associatedStreet"; got != want {
		t.Errorf("localization type = %q, want %q", got, want)
	}
	if !localized.Kinds.Has(osmrepo.RelationTranslation) {
		t.Errorf("localization kinds = %b, want RelationTranslation", localized.Kinds)
	}
	if !localized.Object.Visible {
		t.Error("localization relation is not visible")
	}
	if _, err := repo.RelationPolygon(localized.Object); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("RelationPolygon(localization) error = %v, want osmrepo.ErrNotFound", err)
	}

	geometry := rels[1]
	if geometry.Object.ID != 2 {
		t.Errorf("geometry relation id = %d, want 2", geometry.Object.ID)
	}
	if !geometry.Kinds.Has(osmrepo.RelationArea) {
		t.Errorf("geometry kinds = %b, want RelationArea", geometry.Kinds)
	}
	if !geometry.Object.Visible {
		t.Error("geometry relation is not visible")
	}
	if got, want := geometry.Object.Tags.Find("type"), "multipolygon"; got != want {
		t.Errorf("restored type = %q, want %q", got, want)
	}
	if got, want := geometry.Object.Tags.Find("landuse"), "quarry"; got != want {
		t.Errorf("landuse = %q, want %q", got, want)
	}
	if got, want := geometry.Object.Tags.Find("name"), "Test Quarry"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	stored, err := repo.RelationPolygon(geometry.Object)
	if err != nil {
		t.Fatalf("RelationPolygon: %v", err)
	}
	if !stored.Equal(poly) {
		t.Errorf("RelationPolygon = %v, want %v", stored, poly)
	}

	if _, err := repo.RelationPolygon(&osm.Relation{ID: 999}); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("RelationPolygon(unknown) error = %v, want osmrepo.ErrNotFound", err)
	}
	if _, err := repo.RelationPolygon(nil); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("RelationPolygon(nil) error = %v, want osmrepo.ErrNotFound", err)
	}

	geometryQueries := queries.queries("geometry")
	if len(geometryQueries) != 1 {
		t.Fatalf("got %d geometry queries, want 1", len(geometryQueries))
	}
	for _, want := range []string{
		"FROM postpass_polygon p",
		"p.osm_type = 'R'",
		// The area case clips the fillable relations, the ELSE branch keeps
		// the full geometry for building relations.
		"CASE WHEN p.tags->>'landuse' IN ('quarry','industrial')",
		"THEN ST_CollectionExtract(ST_Intersection(p.geom, ST_MakeEnvelope(-10,-5,10,5,4326)), 3)",
		"ELSE p.geom",
		"END), 'base64') AS geom",
		// Zones have their own stream and are not selected here.
		"  AND (\n" +
			"        p.tags->>'landuse' IN ('quarry','industrial')\n" +
			"     OR p.tags->>'boundary' = 'protected_area'\n" +
			"     OR (p.tags ? 'building' AND p.tags ? 'addr:housenumber' AND p.tags ? 'addr:street')\n" +
			"  )\n",
		// The bbox is exact: && keeps the GiST index bound, ST_Intersects
		// drops a bbox overlap that does not intersect the envelope.
		"p.geom && ST_MakeEnvelope(-10,-5,10,5,4326)",
		"ST_Intersects(p.geom, ST_MakeEnvelope(-10,-5,10,5,4326))",
		"p.osm_id > 0",
		"ORDER BY p.osm_id",
		"LIMIT 1000",
	} {
		if !strings.Contains(geometryQueries[0], want) {
			t.Errorf("geometry query missing %q:\n%s", want, geometryQueries[0])
		}
	}
	// Postpass strips the relation type from postpass_polygon tags, so a
	// filter on it would select nothing.
	if strings.Contains(geometryQueries[0], "tags->>'type'") {
		t.Errorf("geometry query filters on the stripped type tag:\n%s", geometryQueries[0])
	}
	// Zone relations have their own stream and must not be returned here.
	for _, selector := range []string{"admin_level", "p.tags->>'place'"} {
		if strings.Contains(geometryQueries[0], selector) {
			t.Errorf("geometry query still selects zones via %q:\n%s", selector, geometryQueries[0])
		}
	}

	localizationQueries := queries.queries("localization")
	if len(localizationQueries) != 1 {
		t.Fatalf("got %d localization queries, want 1", len(localizationQueries))
	}
	for _, want := range []string{
		"FROM planet_osm_rels",
		"tags->>'type' IN ('associatedStreet','route')",
		"tags ? 'name'",
		"tags ? 'name:ru'",
		"id > 0",
		"ORDER BY id",
		"LIMIT 1000",
	} {
		if !strings.Contains(localizationQueries[0], want) {
			t.Errorf("localization query missing %q:\n%s", want, localizationQueries[0])
		}
	}
}

func TestIterRelationsRestoresMissingTypeTag(t *testing.T) {
	poly := testRelationPolygon()
	rows := []string{
		// postpass_polygon never stores the type tag: Postpass reads it into a
		// flex variable before writing the tags.
		geometryRelationRow(t, 1, map[string]string{"landuse": "industrial", "name": "No Type"}, poly),
		// A source that does provide the tag keeps its value.
		geometryRelationRow(t, 2, map[string]string{"type": "boundary", "boundary": "protected_area", "name": "With Type"}, poly),
	}

	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "geometry" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		if page > 1 {
			return nil
		}
		return rows
	})

	repo, _ := newRelationRepository(t, srv.URL, nil)
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{1, 2}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}

	for i, wantType := range []string{"multipolygon", "boundary"} {
		rel := rels[i]
		if got := rel.Object.Tags.Find("type"); got != wantType {
			t.Errorf("relation %d type = %q, want %q", rel.Object.ID, got, wantType)
		}
		stored, err := repo.RelationPolygon(rel.Object)
		if err != nil {
			t.Errorf("relation %d: %v", rel.Object.ID, err)
			continue
		}
		if !stored.Equal(poly) {
			t.Errorf("relation %d polygon = %v, want %v", rel.Object.ID, stored, poly)
		}
	}
}

func TestIterRelationsAreaAndBuildingRelations(t *testing.T) {
	cases := []struct {
		id   int64
		tags map[string]string
		poly orb.MultiPolygon
	}{
		{
			id:   10,
			tags: map[string]string{"type": "multipolygon", "landuse": "quarry", "name": "Quarry"},
			poly: orb.MultiPolygon{{{{10, 10}, {11, 10}, {11, 11}, {10, 10}}}},
		},
		{
			id:   11,
			tags: map[string]string{"type": "multipolygon", "landuse": "industrial", "name": "Factory"},
			poly: orb.MultiPolygon{{{{20, 20}, {21, 20}, {21, 21}, {20, 20}}}},
		},
		{
			id:   12,
			tags: map[string]string{"type": "boundary", "boundary": "protected_area", "name": "Reserve"},
			poly: orb.MultiPolygon{{{{30, 30}, {31, 30}, {31, 31}, {30, 30}}}},
		},
		{
			id: 13,
			tags: map[string]string{
				"type":             "multipolygon",
				"building":         "yes",
				"addr:housenumber": "1",
				"addr:street":      "Main Street",
			},
			poly: orb.MultiPolygon{{{{40, 40}, {41, 40}, {41, 41}, {40, 40}}}},
		},
	}

	rows := make([]string, len(cases))
	for i, tc := range cases {
		rows[i] = geometryRelationRow(t, tc.id, tc.tags, tc.poly)
	}

	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "geometry" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		if page > 1 {
			return nil
		}
		return rows
	})

	repo, _ := newRelationRepository(t, srv.URL, nil)
	rels := collectRelations(t, repo)
	if len(rels) != len(cases) {
		t.Fatalf("got %d relations, want %d", len(rels), len(cases))
	}
	for i, tc := range cases {
		if rels[i].Object.ID != osm.RelationID(tc.id) {
			t.Errorf("relation %d id = %d, want %d", i, rels[i].Object.ID, tc.id)
		}
		stored, err := repo.RelationPolygon(rels[i].Object)
		if err != nil {
			t.Errorf("relation %d: %v", tc.id, err)
			continue
		}
		if !stored.Equal(tc.poly) {
			t.Errorf("relation %d polygon = %v, want %v", tc.id, stored, tc.poly)
		}
	}
}

func TestIterRelationsClipsAreaGeometry(t *testing.T) {
	// The endpoint clips quarry/industrial/protected-area geometry to the
	// query envelope with ST_CollectionExtract(ST_Intersection(...), 3), so
	// the stored polygon is the clipped one and the generator's Poisson fill
	// can only scatter points inside the bbox.
	clipped := orb.MultiPolygon{
		{{{0, 0}, {1, 0}, {1, 1}, {0, 1}, {0, 0}}},
	}
	rows := []string{
		geometryRelationRow(t, 20, map[string]string{"landuse": "industrial", "name": "Factory"}, clipped),
		geometryRelationRow(t, 21, map[string]string{"boundary": "protected_area", "name": "Reserve"}, clipped),
		// An area that only grazes the envelope has no polygon after the
		// clip: ST_CollectionExtract returns an empty geometry, which the
		// decoder treats like any other unusable polygon and skips.
		geometryRelationRow(t, 22, map[string]string{"landuse": "quarry", "name": "Quarry"}, orb.MultiPolygon{}),
	}

	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "geometry" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		if page > 1 {
			return nil
		}
		return rows
	})

	repo, logs := newRelationRepository(t, srv.URL, nil)
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{20, 21}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want %v (the empty clipped area is skipped)", got, want)
	}

	for i, want := range []orb.MultiPolygon{clipped, clipped} {
		stored, err := repo.RelationPolygon(rels[i].Object)
		if err != nil {
			t.Errorf("relation %d: %v", rels[i].Object.ID, err)
			continue
		}
		if !stored.Equal(want) {
			t.Errorf("relation %d polygon = %v, want %v", rels[i].Object.ID, stored, want)
		}
	}

	if logText := logs.String(); !strings.Contains(logText, "id=22") || !strings.Contains(logText, "skipping relation") {
		t.Errorf("missing skip warning for the empty clipped area:\n%s", logText)
	}
}

func TestIterRelationsMergeOrder(t *testing.T) {
	geometryRows := []string{
		geometryRelationRow(t, 2, map[string]string{"type": "multipolygon", "landuse": "quarry", "name": "Two"},
			orb.MultiPolygon{{{{2, 2}, {3, 2}, {3, 3}, {2, 2}}}}),
		geometryRelationRow(t, 4, map[string]string{"type": "multipolygon", "landuse": "industrial", "name": "Four"},
			orb.MultiPolygon{{{{4, 4}, {5, 4}, {5, 5}, {4, 4}}}}),
	}
	localizationRows := []string{
		localizationRelationRow(t, 1, map[string]string{"type": "associatedStreet", "name": "One", "name:ru": "Один"}),
		localizationRelationRow(t, 3, map[string]string{"type": "route", "name": "Three", "name:ru": "Три"}),
	}

	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "geometry":
			return geometryRows
		case "localization":
			return localizationRows
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want merged ascending order %v", got, want)
	}
	for _, id := range []osm.RelationID{1, 3} {
		rel := rels[slices.Index(relationIDs(rels), id)]
		if !rel.Kinds.Has(osmrepo.RelationTranslation) {
			t.Errorf("relation %d kinds = %b, want RelationTranslation", id, rel.Kinds)
		}
		if _, err := repo.RelationPolygon(rel.Object); !errors.Is(err, osmrepo.ErrNotFound) {
			t.Errorf("localization relation %d polygon error = %v, want osmrepo.ErrNotFound", id, err)
		}
	}
	for _, id := range []osm.RelationID{2, 4} {
		rel := rels[slices.Index(relationIDs(rels), id)]
		if !rel.Kinds.Has(osmrepo.RelationArea) {
			t.Errorf("relation %d kinds = %b, want RelationArea", id, rel.Kinds)
		}
		if _, err := repo.RelationPolygon(rel.Object); err != nil {
			t.Errorf("geometry relation %d has no stored polygon: %v", id, err)
		}
	}
}

func TestIterRelationsDuplicateID(t *testing.T) {
	poly := testRelationPolygon()
	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if page > 1 {
			return nil
		}
		switch kind {
		case "geometry":
			return []string{geometryRelationRow(t, 7, map[string]string{
				"type": "boundary", "boundary": "protected_area", "name": "Reserve",
			}, poly)}
		case "localization":
			return []string{localizationRelationRow(t, 7, map[string]string{
				"type": "route", "name": "Route", "name:ru": "Маршрут",
			})}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })
	rels := collectRelations(t, repo)
	if len(rels) != 1 {
		t.Fatalf("got %d relations, want the duplicate id yielded once", len(rels))
	}
	if rels[0].Object.ID != 7 {
		t.Errorf("relation id = %d, want 7", rels[0].Object.ID)
	}
	if got, want := rels[0].Object.Tags.Find("type"), "boundary"; got != want {
		t.Errorf("type = %q, want the geometry variant %q", got, want)
	}
	stored, err := repo.RelationPolygon(rels[0].Object)
	if err != nil || !stored.Equal(poly) {
		t.Errorf("RelationPolygon = %v, %v; want the geometry polygon", stored, err)
	}
}

func TestIterRelationsPagination(t *testing.T) {
	geometryPage1 := []string{
		geometryRelationRow(t, 1, map[string]string{"type": "multipolygon", "landuse": "industrial", "name": "One"},
			orb.MultiPolygon{{{{1, 1}, {2, 1}, {2, 2}, {1, 1}}}}),
		geometryRelationRow(t, 2, map[string]string{"type": "multipolygon", "landuse": "quarry", "name": "Two"},
			orb.MultiPolygon{{{{2, 2}, {3, 2}, {3, 3}, {2, 2}}}}),
	}
	geometryPage2 := []string{
		geometryRelationRow(t, 4, map[string]string{"type": "multipolygon", "boundary": "protected_area", "name": "Four"},
			orb.MultiPolygon{{{{4, 4}, {5, 4}, {5, 5}, {4, 4}}}}),
	}
	localizationPage1 := []string{
		localizationRelationRow(t, 5, map[string]string{"type": "associatedStreet", "name": "Five", "name:ru": "Пять"}),
		localizationRelationRow(t, 6, map[string]string{"type": "associatedStreet", "name": "Six", "name:ru": "Шесть"}),
	}
	localizationPage2 := []string{
		localizationRelationRow(t, 8, map[string]string{"type": "associatedStreet", "name": "Eight", "name:ru": "Восемь"}),
	}

	srv, queries := serveRelations(t, func(kind string, page int, sql string) []string {
		switch kind {
		case "geometry":
			switch page {
			case 1:
				return geometryPage1
			case 2:
				return geometryPage2
			default:
				t.Errorf("unexpected geometry page %d", page)
				return nil
			}
		case "localization":
			switch page {
			case 1:
				return localizationPage1
			case 2:
				return localizationPage2
			default:
				t.Errorf("unexpected localization page %d", page)
				return nil
			}
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) {
		c.PageSize = 2
		c.Locale = "ru"
	})
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{1, 2, 4, 5, 6, 8}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}

	geometryQueries := queries.queries("geometry")
	if len(geometryQueries) != 2 {
		t.Fatalf("got %d geometry queries, want 2", len(geometryQueries))
	}
	if !strings.Contains(geometryQueries[0], "p.osm_id > 0") {
		t.Errorf("first geometry query has no initial keyset:\n%s", geometryQueries[0])
	}
	if !strings.Contains(geometryQueries[1], "p.osm_id > 2") {
		t.Errorf("second geometry query does not continue after page 1:\n%s", geometryQueries[1])
	}
	if !strings.Contains(geometryQueries[1], "LIMIT 2") {
		t.Errorf("second geometry query has no page limit:\n%s", geometryQueries[1])
	}

	localizationQueries := queries.queries("localization")
	if len(localizationQueries) != 2 {
		t.Fatalf("got %d localization queries, want 2", len(localizationQueries))
	}
	if !strings.Contains(localizationQueries[0], "id > 0") {
		t.Errorf("first localization query has no initial keyset:\n%s", localizationQueries[0])
	}
	if !strings.Contains(localizationQueries[1], "id > 6") {
		t.Errorf("second localization query does not continue after page 1:\n%s", localizationQueries[1])
	}
	if !strings.Contains(localizationQueries[1], "LIMIT 2") {
		t.Errorf("second localization query has no page limit:\n%s", localizationQueries[1])
	}
}

func TestIterRelationsWithoutLocale(t *testing.T) {
	srv, queries := serveRelations(t, func(kind string, page int, sql string) []string {
		switch kind {
		case "geometry":
			if page > 1 {
				return nil
			}
			return []string{geometryRelationRow(t, 1, map[string]string{
				"type": "multipolygon", "landuse": "quarry", "name": "Quarry",
			}, testRelationPolygon())}
		case "localization":
			t.Error("localization query issued with an empty Locale")
			return nil
		default:
			t.Errorf("unexpected %s query", kind)
			return nil
		}
	})

	repo, _ := newRelationRepository(t, srv.URL, nil)
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{1}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want %v", got, want)
	}
	if got := len(queries.queries("localization")); got != 0 {
		t.Errorf("got %d localization queries with an empty Locale, want 0", got)
	}
	if got := len(queries.queries("geometry")); got != 1 {
		t.Errorf("got %d geometry queries, want 1", got)
	}
}

func TestConfigLocaleValidation(t *testing.T) {
	for _, locale := range []string{"ru", "be", "zh-Hans", "sr-Latn", "en_US", "x-1"} {
		repo, err := New(Config{BBox: testBBox(), Locale: locale})
		if err != nil {
			t.Errorf("New(Locale=%q): %v", locale, err)
			continue
		}
		if repo.locale != locale {
			t.Errorf("repo.locale = %q, want %q", repo.locale, locale)
		}
		_ = repo.Close()
	}

	for _, locale := range []string{
		"ru ru",
		"name:ru",
		"ru:name",
		"ru'; DROP TABLE planet_osm_rels; --",
		"ru\n",
		"ru/..",
		"ru,be",
		"über",
		"*",
	} {
		if _, err := New(Config{BBox: testBBox(), Locale: locale}); err == nil {
			t.Errorf("New(Locale=%q) succeeded, want a validation error", locale)
		}
	}
}

func TestIterRelationsSkipsUnusableGeometry(t *testing.T) {
	goodPoly := testRelationPolygon()
	rows := []string{
		relationRowJSON(t, 1, map[string]string{"type": "multipolygon", "landuse": "industrial"},
			map[string]any{"geom": "%%% not base64 %%%"}),
		relationRowJSON(t, 2, map[string]string{"type": "multipolygon", "landuse": "industrial"},
			map[string]any{"geom": base64.StdEncoding.EncodeToString([]byte("not wkb at all"))}),
		geometryRelationRow(t, 3, map[string]string{"type": "multipolygon", "landuse": "industrial"},
			orb.LineString{{1, 1}, {2, 2}}),
		geometryRelationRow(t, 4, map[string]string{"type": "multipolygon", "landuse": "industrial"},
			orb.MultiPolygon{}),
		geometryRelationRow(t, 5, map[string]string{"type": "multipolygon", "landuse": "industrial"},
			orb.Polygon{}),
		relationRowJSON(t, 6, map[string]string{"type": "multipolygon", "landuse": "industrial"},
			map[string]any{"geom": nil}),
		geometryRelationRow(t, 7, map[string]string{"type": "multipolygon", "landuse": "industrial", "name": "Good"}, goodPoly),
	}

	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "geometry" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		if page > 1 {
			return nil
		}
		return rows
	})

	repo, logs := newRelationRepository(t, srv.URL, nil)
	rels := collectRelations(t, repo)
	if got, want := relationIDs(rels), []osm.RelationID{7}; !slices.Equal(got, want) {
		t.Fatalf("relation ids = %v, want %v (unusable relations must be skipped, not abort)", got, want)
	}
	if _, err := repo.RelationPolygon(rels[0].Object); err != nil {
		t.Errorf("the good relation has no stored polygon: %v", err)
	}

	logText := logs.String()
	for _, id := range []string{"id=1", "id=2", "id=3", "id=4", "id=5", "id=6"} {
		if !strings.Contains(logText, id) {
			t.Errorf("missing warning for relation %s:\n%s", id, logText)
		}
	}
	if !strings.Contains(logText, "skipping relation") {
		t.Errorf("warnings do not say the relation was skipped:\n%s", logText)
	}
}

func TestIterRelationsEmptyResult(t *testing.T) {
	srv, queries := serveRelations(t, func(kind string, page int, sql string) []string {
		return nil
	})

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) { c.Locale = "ru" })
	rels := collectRelations(t, repo)
	if len(rels) != 0 {
		t.Fatalf("got %d relations, want none", len(rels))
	}
	if _, err := repo.RelationPolygon(&osm.Relation{ID: 1}); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("RelationPolygon error = %v, want osmrepo.ErrNotFound", err)
	}
	if got := len(queries.queries("geometry")); got != 1 {
		t.Errorf("got %d geometry queries, want 1", got)
	}
	if got := len(queries.queries("localization")); got != 1 {
		t.Errorf("got %d localization queries, want 1", got)
	}
}

func TestIterRelationsResetsPolygons(t *testing.T) {
	poly := testRelationPolygon()
	row := geometryRelationRow(t, 1, map[string]string{
		"type": "multipolygon", "landuse": "industrial", "name": "One",
	}, poly)

	var mu sync.Mutex
	geometryRequests := 0
	srv, _ := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "geometry" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		mu.Lock()
		geometryRequests++
		n := geometryRequests
		mu.Unlock()
		if n == 1 && page == 1 {
			return []string{row}
		}
		return nil
	})

	repo, _ := newRelationRepository(t, srv.URL, nil)
	first := collectRelations(t, repo)
	if len(first) != 1 {
		t.Fatalf("got %d relations in the first iteration, want 1", len(first))
	}
	if _, err := repo.RelationPolygon(first[0].Object); err != nil {
		t.Errorf("the polygon was dropped when the iterator ended: %v", err)
	}

	second := collectRelations(t, repo)
	if len(second) != 0 {
		t.Fatalf("got %d relations in the second iteration, want none", len(second))
	}
	if _, err := repo.RelationPolygon(first[0].Object); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("polygon map error = %v, want osmrepo.ErrNotFound", err)
	}
}

func TestIterRelationsQueryErrorIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = capturePost(t, r)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("syntax error at or near SELECT"))
	}))
	t.Cleanup(srv.Close)

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) { c.MaxRetries = 1 })
	var (
		rels   []osmrepo.Relation
		gotErr error
	)
	for rel, err := range repo.IterRelations() {
		if err != nil {
			gotErr = err
			break
		}
		rels = append(rels, rel)
	}
	if len(rels) != 0 {
		t.Errorf("got %d relations before the error, want none", len(rels))
	}
	if gotErr == nil {
		t.Fatal("expected the query error to be yielded")
	}
	if !strings.Contains(gotErr.Error(), "400") || !strings.Contains(gotErr.Error(), "syntax error") {
		t.Errorf("error = %v, want the HTTP status and response body", gotErr)
	}
}

func TestIterZones(t *testing.T) {
	countryPoly := orb.MultiPolygon{{{{10, 10}, {11, 10}, {11, 11}, {10, 10}}}}
	regionPoly := orb.MultiPolygon{{{{20, 20}, {21, 20}, {21, 21}, {20, 20}}}}
	placePoly := orb.MultiPolygon{{{{30, 30}, {31, 30}, {31, 31}, {30, 30}}}}

	rows := []string{
		// Postpass strips the type tag: the zone decoder restores it before
		// ClassifyZone runs.
		geometryRelationRow(t, 10, map[string]string{"admin_level": "2", "name": "Country"}, countryPoly),
		geometryRelationRow(t, 20, map[string]string{
			"type": "boundary", "boundary": "administrative", "admin_level": "4", "name": "Region",
		}, regionPoly),
		geometryRelationRow(t, 30, map[string]string{"type": "multipolygon", "place": "city", "name": "City"}, placePoly),
		// An area row can appear in the table but does not classify as a zone.
		geometryRelationRow(t, 40, map[string]string{"landuse": "industrial", "name": "Factory"}, regionPoly),
		// A place tag with a non-zone type does not classify either.
		geometryRelationRow(t, 41, map[string]string{"type": "site", "place": "city", "name": "Site"}, placePoly),
		// Unusable rows are logged and skipped without ending the stream.
		relationRowJSON(t, 50, map[string]string{"admin_level": "2", "name": "No Geometry"}, nil),
		relationRowJSON(t, 60, map[string]string{"admin_level": "2", "name": "Bad Geometry"},
			map[string]any{"geom": "%%% not base64 %%%"}),
		// admin_level takes precedence over place, so level 5 stays a place.
		geometryRelationRow(t, 70, map[string]string{
			"type": "boundary", "admin_level": "5", "place": "city", "name": "Place Level 5",
		}, placePoly),
	}

	srv, queries := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "zone" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		if page > 1 {
			return nil
		}
		return rows
	})

	repo, logs := newRelationRepository(t, srv.URL, nil)
	zones := collectZones(t, repo)
	if got, want := zoneIDs(zones), []int64{10, 20, 30, 70}; !slices.Equal(got, want) {
		t.Fatalf("zone ids = %v, want %v", got, want)
	}

	wantKinds := []osmrepo.ZoneKind{
		osmrepo.ZoneCountry,
		osmrepo.ZoneRegion,
		osmrepo.ZonePlace,
		osmrepo.ZonePlace,
	}
	wantPolys := []orb.MultiPolygon{countryPoly, regionPoly, placePoly, placePoly}
	for i, zone := range zones {
		if zone.Kind != wantKinds[i] {
			t.Errorf("zone %d kind = %v, want %v", zone.ID, zone.Kind, wantKinds[i])
		}
		if !zone.Polygon.Equal(wantPolys[i]) {
			t.Errorf("zone %d polygon = %v, want %v", zone.ID, zone.Polygon, wantPolys[i])
		}
		if !zone.Tags.HasTag("type") {
			t.Errorf("zone %d has no restored type tag", zone.ID)
		}
	}

	if got := zones[0].Tags.Find("name"); got != "Country" {
		t.Errorf("zone 10 name = %q, want Country", got)
	}
	if got := zones[1].Tags.Find("boundary"); got != "administrative" {
		t.Errorf("zone 20 boundary = %q, want administrative", got)
	}

	// Zones carry their own polygon; RelationPolygon stays for the
	// building/area stream.
	if _, err := repo.RelationPolygon(&osm.Relation{ID: 10}); !errors.Is(err, osmrepo.ErrNotFound) {
		t.Errorf("RelationPolygon(zone) error = %v, want ErrNotFound", err)
	}

	zoneQueries := queries.queries("zone")
	if len(zoneQueries) != 1 {
		t.Fatalf("got %d zone queries, want 1", len(zoneQueries))
	}
	sql := zoneQueries[0]
	for _, want := range []string{
		"FROM postpass_polygon p",
		"p.osm_type = 'R'",
		"ST_AsBinary(p.geom)",
		"p.tags->>'admin_level' IN ('2','4')",
		"p.tags->>'place' IN ('city','town','village','hamlet','isolated_dwelling','farm')",
		"p.geom && ST_MakeEnvelope(-10,-5,10,5,4326)",
		"ST_Intersects(p.geom, ST_MakeEnvelope(-10,-5,10,5,4326))",
		"p.osm_id > 0",
		"ORDER BY p.osm_id",
		"LIMIT 1000",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("zone query missing %q:\n%s", want, sql)
		}
	}
	// Zones must keep their full geometry: clipping them would break the
	// border trees for a zone that contains the bbox.
	if strings.Contains(sql, "ST_Intersection") {
		t.Errorf("zone query clips the geometry:\n%s", sql)
	}
	// The zone query must not select the building/area kinds.
	for _, unwanted := range []string{"landuse", "protected_area", "'building'"} {
		if strings.Contains(sql, unwanted) {
			t.Errorf("zone query selects %q:\n%s", unwanted, sql)
		}
	}

	logText := logs.String()
	for _, id := range []string{"id=50", "id=60"} {
		if !strings.Contains(logText, id) {
			t.Errorf("missing warning for zone %s:\n%s", id, logText)
		}
	}
	if !strings.Contains(logText, "skipping zone") {
		t.Errorf("warnings do not say the zone was skipped:\n%s", logText)
	}
}

func TestIterZonesPagination(t *testing.T) {
	page1 := []string{
		geometryRelationRow(t, 1, map[string]string{"place": "city", "name": "One"},
			orb.MultiPolygon{{{{1, 1}, {2, 1}, {2, 2}, {1, 1}}}}),
		geometryRelationRow(t, 2, map[string]string{"place": "town", "name": "Two"},
			orb.MultiPolygon{{{{2, 2}, {3, 2}, {3, 3}, {2, 2}}}}),
	}
	page2 := []string{
		geometryRelationRow(t, 4, map[string]string{"place": "village", "name": "Four"},
			orb.MultiPolygon{{{{4, 4}, {5, 4}, {5, 5}, {4, 4}}}}),
	}

	srv, queries := serveRelations(t, func(kind string, page int, sql string) []string {
		if kind != "zone" {
			t.Errorf("unexpected %s query", kind)
			return nil
		}
		switch page {
		case 1:
			return page1
		case 2:
			return page2
		default:
			t.Errorf("unexpected zone page %d", page)
			return nil
		}
	})

	repo, _ := newRelationRepository(t, srv.URL, func(c *Config) { c.PageSize = 2 })
	zones := collectZones(t, repo)
	if got, want := zoneIDs(zones), []int64{1, 2, 4}; !slices.Equal(got, want) {
		t.Fatalf("zone ids = %v, want %v", got, want)
	}

	zoneQueries := queries.queries("zone")
	if len(zoneQueries) != 2 {
		t.Fatalf("got %d zone queries, want 2", len(zoneQueries))
	}
	if !strings.Contains(zoneQueries[0], "p.osm_id > 0") {
		t.Errorf("first zone query has no initial keyset:\n%s", zoneQueries[0])
	}
	if !strings.Contains(zoneQueries[1], "p.osm_id > 2") {
		t.Errorf("second zone query does not continue after page 1:\n%s", zoneQueries[1])
	}
	if !strings.Contains(zoneQueries[1], "LIMIT 2") {
		t.Errorf("second zone query has no page limit:\n%s", zoneQueries[1])
	}
}
