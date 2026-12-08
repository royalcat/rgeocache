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

func formatCoord(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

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

// relationsQuery selects the geometry relations the generator consumes inside
// the bbox, then fetches every member way of that relation set with way(r).
//
// out body returns the relations with their tags and members; way(r) recurses
// down the way members of the relation set regardless of role; out body geom
// returns each member way with its ordered node ids and coordinates. Every
// selector corresponds to an osmrepo.ClassifyRelation branch: addressable
// building relations, industrial/quarry areas and protected areas. Boundaries
// and places (zones) are a later phase.
func (r *Repository) relationsQuery() string {
	bbox := r.bboxClause()
	typeFilter := `["type"~"` + relationTypePattern + `"]`
	return r.queryPrefix() +
		"(rel" + typeFilter + `["building"]["addr:housenumber"]["addr:street"]` + bbox + ";" +
		"rel" + typeFilter + `["landuse"~"^(quarry|industrial)$"]` + bbox + ";" +
		"rel" + typeFilter + `["boundary"="protected_area"]` + bbox + ";);" +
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
	return r.queryPrefix() +
		`rel["type"~"^(associatedStreet|route)$"]["name"]["name:` + r.locale + `"];` +
		"out tags;"
}
