package postpass

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Counts implements osmrepo.Repository. It answers one SQL statement holding a
// filtered count(*) subquery per classified stream, so the endpoint runs one
// aggregate over the configured bbox. The result is cached, including a failure:
// a failed count is logged once and reported as zero, because counts only feed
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
	r.countsOnce.Do(func() {
		counts, err := r.loadCounts(context.Background())
		if err != nil {
			r.logger.Warn("postpass: count query failed, reporting zero counts", "error", err)
			return
		}
		r.counts = counts
	})
	return r.counts
}

// countsRow is the single row the counts query returns. Column names match the
// aliases produced by countsSQL.
type countsRow struct {
	AddressNodes         int64 `json:"address_nodes"`
	RoadWays             int64 `json:"road_ways"`
	BuildingWays         int64 `json:"building_ways"`
	ZoneRelations        int64 `json:"zone_relations"`
	BuildingRelations    int64 `json:"building_relations"`
	AreaRelations        int64 `json:"area_relations"`
	TranslationRelations int64 `json:"translation_relations"`
}

// loadCounts runs the counts query and converts its row.
func (r *Repository) loadCounts(ctx context.Context) (osmrepo.Counts, error) {
	rows, err := r.query(ctx, r.countsSQL())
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

// countsSQL builds the one-statement counts query. Every subquery reuses the
// predicates of the corresponding iterator, with geom && in place of the exact
// ST_Intersects; see Counts for the approximation. The translation subquery is
// only included when Config.Locale is set, exactly like the iterator, and is
// replaced by a literal zero otherwise. The endpoint rejects a trailing
// semicolon, so the statement does not end with one.
func (r *Repository) countsSQL() string {
	env := envelopeExpr(r.bbox)

	translations := "SELECT 0"
	if r.locale != "" {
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

	var b strings.Builder
	b.WriteString("SELECT")
	for i, sub := range subqueries {
		if i == 0 {
			b.WriteString("\n       (")
		} else {
			b.WriteString(",\n       (")
		}
		b.WriteString(sub.sql)
		b.WriteString(") AS ")
		b.WriteString(sub.column)
	}
	b.WriteString("\n")
	return b.String()
}
