package overpass

import (
	"strconv"
	"strings"
	"time"

	"github.com/paulmach/orb"
)

// highwayPattern is the Overpass regex for the cached road network. It mirrors
// osmrepo.IsRoadHighway; the two must stay in sync.
const highwayPattern = "^(motorway|trunk|primary|secondary|tertiary|residential|unclassified)$"

// queryPrefix renders the shared Overpass QL settings block, including the
// trailing semicolon. MaxSize is omitted when unset, leaving the limit to the
// instance.
func (r *Repository) queryPrefix() string {
	var b strings.Builder
	b.WriteString("[out:json][timeout:")
	b.WriteString(strconv.FormatInt(queryTimeoutSeconds(r.queryTimeout), 10))
	b.WriteString("]")
	if r.maxSize > 0 {
		b.WriteString("[maxsize:")
		b.WriteString(strconv.FormatInt(r.maxSize, 10))
		b.WriteString("]")
	}
	b.WriteString(";")
	return b.String()
}

// queryTimeoutSeconds renders a duration as the whole seconds Overpass
// expects, rounding up so a sub-second or non-integral timeout never becomes
// zero.
func queryTimeoutSeconds(d time.Duration) int64 {
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	return max(secs, 1)
}

// bboxClause renders the configured envelope as Overpass QL
// (south,west,north,east).
func (r *Repository) bboxClause() string {
	return bboxClause(r.bbox)
}

func bboxClause(b orb.Bound) string {
	return "(" +
		formatCoord(b.Min.Y()) + "," +
		formatCoord(b.Min.X()) + "," +
		formatCoord(b.Max.Y()) + "," +
		formatCoord(b.Max.X()) + ")"
}

// expandBBox grows b by margin degrees on every side and clamps the result to
// the valid latitude and longitude ranges. It deliberately does not wrap
// across the antimeridian: a bbox that reaches ±180° loses the part of the
// margin beyond it, because a wrapped query would be a different region.
func expandBBox(b orb.Bound, margin float64) orb.Bound {
	if margin <= 0 {
		return b
	}
	return orb.Bound{
		Min: orb.Point{
			clampCoord(b.Min.X()-margin, -180, 180),
			clampCoord(b.Min.Y()-margin, -90, 90),
		},
		Max: orb.Point{
			clampCoord(b.Max.X()+margin, -180, 180),
			clampCoord(b.Max.Y()+margin, -90, 90),
		},
	}
}

func clampCoord(v, lo, hi float64) float64 { return min(max(v, lo), hi) }

// formatPoint renders a point as the lat,lon pair is_in expects.
func formatPoint(p orb.Point) string {
	return formatCoord(p.Y()) + "," + formatCoord(p.X())
}

func formatCoord(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// samplePoints returns the is_in sample points of an n x n grid over b. The
// grid includes both bbox corners and, for an odd n, the center. n is clamped
// to 1..MaxZoneSampleGrid; a 1x1 grid is the bbox center.
func samplePoints(b orb.Bound, n int) []orb.Point {
	n = min(max(n, 1), MaxZoneSampleGrid)
	if n == 1 {
		return []orb.Point{b.Center()}
	}

	points := make([]orb.Point, 0, n*n)
	for i := range n {
		lat := b.Min.Y() + (b.Max.Y()-b.Min.Y())*float64(i)/float64(n-1)
		for j := range n {
			lon := b.Min.X() + (b.Max.X()-b.Min.X())*float64(j)/float64(n-1)
			points = append(points, orb.Point{lon, lat})
		}
	}
	return points
}

// The stream queries below ask for out body or out body geom: the tag set is not
// projected in Overpass QL, so full tags cross the wire and the shared osmrepo
// projections run in memory. See the package documentation.

// addressNodesQuery selects the addressable nodes inside the bbox.
func (r *Repository) addressNodesQuery() string {
	return r.queryPrefix() +
		`node["addr:housenumber"]["addr:street"]["building"]` + r.bboxClause() +
		";out body;"
}

// waysQuery selects the cached highways and addressable building ways inside
// the bbox. out body geom returns both the ordered node ids and the geometry,
// and asc makes the object-id ordering explicit. A way matched by both
// selectors is returned once by the union; the shared classifier decides which
// role it plays.
func (r *Repository) waysQuery() string {
	bbox := r.bboxClause()
	return r.queryPrefix() +
		`(way["highway"~"` + highwayPattern + `"]` + bbox + ";" +
		`way["building"]["addr:housenumber"]["addr:street"]` + bbox + ";);" +
		"out body geom asc;"
}

// relationTypePattern is the Overpass regex for the relation types whose
// geometry the generator consumes. It mirrors the cases in
// osmrepo.ClassifyRelation; the two must stay in sync.
const relationTypePattern = "^(boundary|multipolygon)$"

// relationTypeFilter is the relation selector for those types.
const relationTypeFilter = `["type"~"` + relationTypePattern + `"]`

// zoneAdminLevelFilter selects the admin levels that feed the border trees. It
// mirrors the admin_level cases in osmrepo.ClassifyZone; the two must stay in
// sync.
const zoneAdminLevelFilter = `["admin_level"~"^(2|4)$"]`

// zonePlaceFilter selects the place values that feed the border trees. It
// mirrors the place cases in osmrepo.ClassifyZone; the two must stay in sync.
const zonePlaceFilter = `["place"~"^(city|town|village|hamlet|isolated_dwelling|farm)$"]`

// relationsQuery selects the geometry relations the generator consumes inside
// the bbox, then fetches every member way of that relation set with way(r).
//
// out body returns the relations with their tags and members; way(r) recurses
// down the way members of the relation set regardless of role; out body geom
// returns each member way with its ordered node ids and coordinates. Every
// selector corresponds to an osmrepo.ClassifyRelation branch: addressable
// building relations, industrial/quarry areas and protected areas. Admin and
// place zones are discovered separately by loadZones, because a bbox relation
// filter misses a zone that contains the bbox without a member inside it.
func (r *Repository) relationsQuery() string {
	bbox := r.bboxClause()
	return r.queryPrefix() +
		"(rel" + relationTypeFilter + `["building"]["addr:housenumber"]["addr:street"]` + bbox + ";" +
		"rel" + relationTypeFilter + `["landuse"~"^(quarry|industrial)$"]` + bbox + ";" +
		"rel" + relationTypeFilter + `["boundary"="protected_area"]` + bbox + ";);" +
		"out body;" +
		"way(r);" +
		"out body geom asc;"
}

// zoneSampleQuery selects the admin and place areas that contain one sample
// point, then the pivot relations behind those areas.
//
// is_in(lat,lon) fills the default set with the areas that contain the point;
// the area._ selectors filter that set by the same admin levels and place
// values osmrepo.ClassifyRelation accepts; rel(pivot) turns the surviving
// areas back into their relations. out ids keeps the response to type and id,
// so no tags or geometry are transferred for a point that may sit inside many
// administrative areas.
//
// area._ is the documented way to filter the is_in result set. An endpoint
// that rejects it is handled by the zone scan as a tolerable capability gap;
// see isUnsupportedAreaSelect.
func (r *Repository) zoneSampleQuery(p orb.Point) string {
	return r.queryPrefix() +
		"is_in(" + formatPoint(p) + ");" +
		"(" +
		"area._" + zoneAdminLevelFilter + ";" +
		"area._" + zonePlaceFilter + ";" +
		");" +
		"rel(pivot);" +
		"out ids;"
}

// zoneMarginQuery selects the place relations whose boundary may reach into the
// bbox, using a bbox expanded by ZoneMarginDegrees. The area index behind
// is_in may not cover place relations, so this query is what finds a place
// boundary that contains the bbox but has no member way inside it. The
// expanded box is clamped and never wraps across the antimeridian; see
// expandBBox.
func (r *Repository) zoneMarginQuery() string {
	return r.queryPrefix() +
		"rel" + relationTypeFilter + zonePlaceFilter +
		bboxClause(expandBBox(r.bbox, r.zoneMargin)) +
		";out ids;"
}

// zoneFetchQuery fetches the discovered zone relations with their members and
// every member way with geometry, so BuildPolygon can assemble the rings. The
// id list is expected to be small; it is sent as one query.
func (r *Repository) zoneFetchQuery(ids []int64) string {
	list := make([]string, len(ids))
	for i, id := range ids {
		list[i] = strconv.FormatInt(id, 10)
	}
	return r.queryPrefix() +
		"rel(id:" + strings.Join(list, ",") + ");" +
		"out body;" +
		"way(r);" +
		"out body geom asc;"
}

// translationsQuery selects the relations that translate an official name into
// Config.Locale. There is deliberately no bbox: a translation is global, so a
// geographic restriction would miss translations for names inside the envelope
// whose relation members lie outside it. The locale is validated in New, so it
// is safe to embed in the name:<locale> tag key.
func (r *Repository) translationsQuery() string {
	return r.queryPrefix() + r.translationSelector() + ";out tags;"
}

// translationSelector is the relation selector shared by the translation
// stream and its count query. The locale is validated in New.
func (r *Repository) translationSelector() string {
	return `rel["type"~"^(associatedStreet|route)$"]["name"]["name:` + r.locale + `"]`
}

// The count queries below mirror the selectors of the streams they measure and
// replace their output statement with out count, which asks the endpoint for
// the element totals alone instead of the objects themselves. They take the
// bbox as an argument because the tile planner counts arbitrary candidate
// tiles; Counts passes the configured one. See Counts.

// addressNodesCountQuery counts the addressable nodes inside b.
func (r *Repository) addressNodesCountQuery(b orb.Bound) string {
	return r.queryPrefix() +
		`node["addr:housenumber"]["addr:street"]["building"]` + bboxClause(b) +
		";out count;"
}

// roadWaysCountQuery counts the cached highway ways inside b.
func (r *Repository) roadWaysCountQuery(b orb.Bound) string {
	return r.queryPrefix() +
		`way["highway"~"` + highwayPattern + `"]` + bboxClause(b) +
		";out count;"
}

// buildingWaysCountQuery counts the addressable building ways inside b.
func (r *Repository) buildingWaysCountQuery(b orb.Bound) string {
	return r.queryPrefix() +
		`way["building"]["addr:housenumber"]["addr:street"]` + bboxClause(b) +
		";out count;"
}

// buildingRelationsCountQuery counts the addressable building relations inside
// b.
func (r *Repository) buildingRelationsCountQuery(b orb.Bound) string {
	return r.queryPrefix() +
		"rel" + relationTypeFilter + `["building"]["addr:housenumber"]["addr:street"]` + bboxClause(b) +
		";out count;"
}

// areaRelationsCountQuery counts the industrial/quarry and protected area
// relations inside b. The union deduplicates a relation matched by both
// selectors, so out count reports the size of the classified area stream.
func (r *Repository) areaRelationsCountQuery(b orb.Bound) string {
	bbox := bboxClause(b)
	return r.queryPrefix() +
		"(rel" + relationTypeFilter + `["landuse"~"^(quarry|industrial)$"]` + bbox + ";" +
		"rel" + relationTypeFilter + `["boundary"="protected_area"]` + bbox + ";);" +
		"out count;"
}

// translationsCountQuery counts the name-translation relations. Like the
// translation stream it has no bbox; the locale is validated in New.
func (r *Repository) translationsCountQuery() string {
	return r.queryPrefix() + r.translationSelector() + ";out count;"
}
