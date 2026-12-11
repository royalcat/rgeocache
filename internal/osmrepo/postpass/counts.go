package postpass

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Counts implements osmrepo.RawRepository. It answers one SQL statement holding a
// filtered count(*) subquery per classified stream, so the endpoint runs one
// aggregate over the configured bbox. The result is cached, including a failure:
// a failed count is logged once and reported as zero, because counts feed
// progress output and must never fail generation.
//
// The statement can be expensive on the public instance: every subquery is a
// full aggregate over the bbox, not a paged read, and the way counts join
// planet_osm_ways for the same tag source the iterators use. That is why it runs
// once, before the progress stages, rather than per stream.
//
// The counts are approximations in both directions. The bbox test is `geom &&`,
// the same cheap index predicate the iterators pair with ST_Intersects, so a
// row whose bounding box merely overlaps the envelope is counted. A building way
// stored in postpass_line instead of postpass_polygon is not counted, which can
// undercount an area where a malformed building ring had to be stored as a line;
// add that subquery if it ever matters. Translation relations have no spatial
// column and are counted globally, matching the iterator.
func (r *Repository) Counts() osmrepo.Counts {
	counts, _ := r.cachedCounts()
	return counts
}

// cachedCounts runs the root count once. The error is kept next to the zero
// result so PlanTiles can fail on a broken count while Counts keeps its
// progress-only contract.
func (r *Repository) cachedCounts() (osmrepo.Counts, error) {
	r.countsOnce.Do(func() {
		counts, err := r.loadCountsAt(context.Background(), r.bbox, true)
		if err != nil {
			r.countsErr = err
			r.logger.Warn("postpass: count query failed, reporting zero counts", "error", err)
			return
		}
		r.counts = counts
	})
	return r.counts, r.countsErr
}

// PlanTiles implements osmrepo.RawRepository. It splits Config.BBox into tiles
// whose approximate workload (osmrepo.Counts.Work) fits TileOptions.
//
// Every candidate tile is measured with a count query for that bbox. The root
// bbox reuses the Counts once-cache, and child results are cached per bbox, so
// a plan never counts the same tile twice. Child counts deliberately omit the
// global translation stream: translations are one repository-wide stream (and
// excluded from Work anyway), so repeating the global query for every tile
// would only add cost.
//
// Unlike Counts, which reports zero on a failed query, PlanTiles returns the
// error: a plan built from silently zero counts would put the whole area in one
// tile.
func (r *Repository) PlanTiles(opts osmrepo.TileOptions) ([]osmrepo.Tile, error) {
	return osmrepo.PlanTiles(r.bbox, opts, func(b orb.Bound) (osmrepo.Counts, error) {
		return r.countTile(b)
	})
}

// tileCount is one cached plan count, including a failure so a plan does not
// retry a tile the endpoint rejected.
type tileCount struct {
	counts osmrepo.Counts
	err    error
}

// countTile measures one candidate tile, caching the result per bbox.
func (r *Repository) countTile(b orb.Bound) (osmrepo.Counts, error) {
	if b == r.bbox {
		return r.cachedCounts()
	}

	key := countKey(b)
	r.planMu.Lock()
	cached, ok := r.planCounts[key]
	r.planMu.Unlock()
	if ok {
		return cached.counts, cached.err
	}

	counts, err := r.loadCountsAt(context.Background(), b, false)

	r.planMu.Lock()
	if r.planCounts == nil {
		r.planCounts = make(map[string]tileCount)
	}
	r.planCounts[key] = tileCount{counts: counts, err: err}
	r.planMu.Unlock()
	return counts, err
}

// countKey identifies a tile bbox in the plan count cache. FormatFloat with
// -1 precision round-trips every finite float64 exactly.
func countKey(b orb.Bound) string {
	return strconv.FormatFloat(b.Min.X(), 'g', -1, 64) + "," +
		strconv.FormatFloat(b.Min.Y(), 'g', -1, 64) + "," +
		strconv.FormatFloat(b.Max.X(), 'g', -1, 64) + "," +
		strconv.FormatFloat(b.Max.Y(), 'g', -1, 64)
}

// countsRow is the single row the counts query returns. Column names match the
// aliases produced by countsSQLFor.
type countsRow struct {
	AddressNodes         int64 `json:"address_nodes"`
	RoadWays             int64 `json:"road_ways"`
	BuildingWays         int64 `json:"building_ways"`
	ZoneRelations        int64 `json:"zone_relations"`
	BuildingRelations    int64 `json:"building_relations"`
	AreaRelations        int64 `json:"area_relations"`
	TranslationRelations int64 `json:"translation_relations"`
}

// loadCountsAt runs the counts query for b and converts its row. A failed
// query is returned as an error; callers decide whether to report zero.
func (r *Repository) loadCountsAt(ctx context.Context, b orb.Bound, includeTranslations bool) (osmrepo.Counts, error) {
	rows, err := r.query(ctx, r.countsSQLFor(b, includeTranslations))
	if err != nil {
		return osmrepo.Counts{}, err
	}
	if len(rows) == 0 {
		// An aggregate SELECT always returns one row; an empty result is
		// treated as zero rather than as an error.
		return osmrepo.Counts{}, nil
	}

	var row countsRow
	if err := json.Unmarshal(rows[0], &row); err != nil {
		return osmrepo.Counts{}, fmt.Errorf("postpass: decode count row: %w", err)
	}
	return osmrepo.Counts{
		AddressNodes:         row.AddressNodes,
		RoadWays:             row.RoadWays,
		BuildingWays:         row.BuildingWays,
		ZoneRelations:        row.ZoneRelations,
		BuildingRelations:    row.BuildingRelations,
		AreaRelations:        row.AreaRelations,
		TranslationRelations: row.TranslationRelations,
	}, nil
}

// countsSQLFor builds the one-statement counts query for b. Every subquery
// reuses the predicates of the corresponding iterator, with geom && in place of
// the exact ST_Intersects; see Counts for the approximation. The translation
// subquery is global and only included when includeTranslations is set and
// Config.Locale is non-empty; without a locale it is a literal zero, and tile
// planning omits it because every tile would repeat the same global count. The
// endpoint rejects a trailing semicolon, so the statement does not end with
// one.
func (r *Repository) countsSQLFor(b orb.Bound, includeTranslations bool) string {
	env := envelopeExpr(b)

	translations := "SELECT 0"
	if includeTranslations && r.locale != "" {
		translations = "SELECT count(*) FROM planet_osm_rels\n" +
			"  WHERE tags->>'type' IN ('associatedStreet','route')\n" +
			"    AND tags ? 'name'\n" +
			"    AND tags ? 'name:" + r.locale + "'"
	}

	subqueries := []struct {
		column string
		sql    string
	}{
		{"address_nodes", "SELECT count(*) FROM postpass_point\n" +
			"  WHERE tags ? 'addr:housenumber'\n" +
			"    AND tags ? 'addr:street'\n" +
			"    AND tags ? 'building'\n" +
			"    AND geom && " + env},

		// The way iterators read tags from planet_osm_ways, so the counts use
		// the same source; the line query only needs the seven highway classes.
		{"road_ways", "SELECT count(*) FROM postpass_line l\n" +
			"  JOIN planet_osm_ways w ON w.id = l.osm_id\n" +
			"  WHERE l.osm_type = 'W'\n" +
			"    AND w.tags->>'highway' IN (" + cachedHighwayClasses + ")\n" +
			"    AND l.geom && " + env},

		// Only polygon-table buildings are counted; a building stored as a
		// line is omitted (see Counts).
		{"building_ways", "SELECT count(*) FROM postpass_polygon p\n" +
			"  JOIN planet_osm_ways w ON w.id = p.osm_id\n" +
			"  WHERE p.osm_type = 'W'\n" +
			"    AND w.tags ? 'building'\n" +
			"    AND w.tags ? 'addr:housenumber'\n" +
			"    AND w.tags ? 'addr:street'\n" +
			"    AND p.geom && " + env},

		{"zone_relations", "SELECT count(*) FROM postpass_polygon p\n" +
			"  WHERE p.osm_type = 'R'\n" +
			"    AND (p.tags->>'admin_level' IN ('2','4')\n" +
			"         OR p.tags->>'place' IN ('city','town','village','hamlet','isolated_dwelling','farm'))\n" +
			"    AND p.geom && " + env},

		{"building_relations", "SELECT count(*) FROM postpass_polygon p\n" +
			"  WHERE p.osm_type = 'R'\n" +
			"    AND p.tags ? 'building'\n" +
			"    AND p.tags ? 'addr:housenumber'\n" +
			"    AND p.tags ? 'addr:street'\n" +
			"    AND p.geom && " + env},

		{"area_relations", "SELECT count(*) FROM postpass_polygon p\n" +
			"  WHERE p.osm_type = 'R'\n" +
			"    AND (p.tags->>'landuse' IN ('quarry','industrial')\n" +
			"         OR p.tags->>'boundary' = 'protected_area')\n" +
			"    AND p.geom && " + env},

		{"translation_relations", translations},
	}

	var query strings.Builder
	query.WriteString("SELECT")
	for i, sub := range subqueries {
		if i == 0 {
			query.WriteString("\n       (")
		} else {
			query.WriteString(",\n       (")
		}
		query.WriteString(sub.sql)
		query.WriteString(") AS ")
		query.WriteString(sub.column)
	}
	query.WriteString("\n")
	return query.String()
}
