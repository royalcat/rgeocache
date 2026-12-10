package overpass

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// localePattern is the shape of a safe OSM locale key. Config.Locale is
// embedded in a tag key in the translation query, so anything that could
// escape the key is rejected in New.
var localePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// IterRelations implements osmrepo.Repository. It yields the classified
// building and area relations the generator consumes and, when Config.Locale
// is set, the name-translation relations, ascending by relation id and at most
// once per id. Zones have their own stream in IterZones and are not returned
// here unless the same relation also classifies as a building or an area.
//
// The geometry of every geometry relation is recorded before the relation is
// yielded, so RelationPolygon can serve the workers that consume it. A single
// relation whose member ways are missing or whose rings do not close is logged
// and skipped, matching the generator's per-object error handling. HTTP,
// response-level and timestamp errors end the iteration and are yielded as the
// second value.
func (r *Repository) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	return func(yield func(osmrepo.Relation, error) bool) {
		relations, err := r.relationScan()
		if err != nil {
			yield(osmrepo.Relation{}, err)
			return
		}
		for _, rel := range relations {
			if !yield(rel, nil) {
				return
			}
		}
	}
}

// IterZones implements osmrepo.Repository. It yields the admin and place zones
// discovered around the bbox, ascending by relation id and at most once per id,
// with their assembled polygons. Zone discovery is separate from the bbox
// geometry query because a zone that contains the bbox may have no member way
// inside it.
//
// The zone scan is cached and replayed like the relation scan. A zone whose
// member ways are missing or whose rings do not close is logged and skipped.
// HTTP, response-level and timestamp errors end the iteration and are yielded
// as the second value.
func (r *Repository) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(yield func(osmrepo.Zone, error) bool) {
		zones, err := r.zoneScan()
		if err != nil {
			yield(osmrepo.Zone{}, err)
			return
		}
		for _, zone := range zones {
			if !yield(zone, nil) {
				return
			}
		}
	}
}

// zoneScan runs the zone discovery and fetch queries once and replays their
// result. A failed scan is cached and replayed too, so a later call cannot
// succeed where the first failed.
func (r *Repository) zoneScan() ([]osmrepo.Zone, error) {
	r.zoneOnce.Do(func() {
		r.zoneList, r.zoneErr = r.loadZones(context.Background())
	})
	return r.zoneList, r.zoneErr
}

// RelationPolygon implements osmrepo.Repository. It returns the geometry
// assembled for a relation by the relation scan. Translation relations, zone
// relations (which carry their polygon in Zone.Polygon) and unknown ids report
// osmrepo.ErrNotFound.
//
// Every call returns a copy: the scan is cached and replayed, and a copy keeps
// a caller that edits a polygon from changing the geometry a later call sees.
// A copy also makes concurrent worker calls independent.
func (r *Repository) RelationPolygon(rel *osm.Relation) (orb.MultiPolygon, error) {
	if rel == nil {
		return nil, osmrepo.ErrNotFound
	}
	r.polysMu.RLock()
	poly, ok := r.polys[int64(rel.ID)]
	r.polysMu.RUnlock()
	if !ok {
		return nil, osmrepo.ErrNotFound
	}
	return cloneMultiPolygon(poly), nil
}

// cloneMultiPolygon deep-copies mp, including every ring's point buffer.
func cloneMultiPolygon(mp orb.MultiPolygon) orb.MultiPolygon {
	if mp == nil {
		return nil
	}
	out := make(orb.MultiPolygon, len(mp))
	for i, poly := range mp {
		out[i] = make(orb.Polygon, len(poly))
		for j, ring := range poly {
			out[i][j] = append(orb.Ring(nil), ring...)
		}
	}
	return out
}

// relationScan runs the relation queries once and replays their result. The
// generator calls IterRelations twice (the fill-cache pass and the parse pass);
// rebuilding the relation set and reissuing the queries would double the work
// and could mix two Overpass snapshots. A failed scan is cached and replayed
// too, so the second call cannot succeed where the first failed.
func (r *Repository) relationScan() ([]osmrepo.Relation, error) {
	r.relOnce.Do(func() {
		r.relList, r.relErr = r.loadRelations(context.Background())
	})
	return r.relList, r.relErr
}

// loadRelations reads the geometry and translation relations and merges them
// into one id-ordered slice. Zones are scanned separately by loadZones.
func (r *Repository) loadRelations(ctx context.Context) ([]osmrepo.Relation, error) {
	geometry, err := r.loadGeometryRelations(ctx)
	if err != nil {
		return nil, err
	}
	translations, err := r.loadTranslationRelations(ctx)
	if err != nil {
		return nil, err
	}
	return mergeRelations(geometry, translations), nil
}

// loadGeometryRelations reads the geometry relations and assembles and records
// the polygon of each one. The response holds the relations first and their
// member ways after them (out body, then way(r) out body geom), so every
// element is decoded before any relation is built.
func (r *Repository) loadGeometryRelations(ctx context.Context) ([]osmrepo.Relation, error) {
	elements, err := r.query(ctx, r.relationsQuery())
	if err != nil {
		return nil, err
	}

	ways, candidates, err := r.decodeRelationResponse(elements)
	if err != nil {
		return nil, err
	}

	relations := make([]osmrepo.Relation, 0, len(candidates))
	for _, rel := range candidates {
		kinds := osmrepo.ClassifyRelation(rel.Tags)
		if kinds == 0 {
			// The query can return a relation whose tags do not actually
			// classify, for example a protected area without the type tag.
			continue
		}
		poly, ok := r.buildRelationPolygon(rel, ways)
		if !ok {
			continue
		}
		r.storePolygon(rel.ID, poly)

		relations = append(relations, osmrepo.Relation{Object: rel, Kinds: kinds})
	}
	return relations, nil
}

// loadZones discovers the admin and place zone relations around the bbox and
// assembles the polygon of each one. Zone discovery is separate from the bbox
// geometry query because a zone that contains the bbox may have no member way
// inside it. The fetch may answer in any order, so the result is sorted by
// relation id before it is cached.
func (r *Repository) loadZones(ctx context.Context) ([]osmrepo.Zone, error) {
	ids, err := r.discoverZoneIDs(ctx)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	elements, err := r.query(ctx, r.zoneFetchQuery(ids))
	if err != nil {
		return nil, err
	}

	ways, candidates, err := r.decodeRelationResponse(elements)
	if err != nil {
		return nil, err
	}

	zones := make([]osmrepo.Zone, 0, len(candidates))
	for _, rel := range candidates {
		// The fetch is by id, so it can serve a relation that stopped
		// classifying between discovery and fetch. Keep only actual zones.
		kind, ok := osmrepo.ClassifyZone(rel.Tags)
		if !ok {
			continue
		}
		poly, ok := r.buildRelationPolygon(rel, ways)
		if !ok {
			continue
		}

		zones = append(zones, osmrepo.Zone{
			ID:      int64(rel.ID),
			Kind:    kind,
			Tags:    rel.Tags,
			Polygon: poly,
		})
	}

	slices.SortFunc(zones, func(a, b osmrepo.Zone) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	return zones, nil
}

// discoverZoneIDs returns the ids of the admin and place relations that can
// affect the bbox, ascending and unique.
//
// The is_in samples find the zones that contain one of the sample points. The
// place margin query finds place relations whose boundary may reach into the
// bbox but whose member ways all lie outside it, which the area index behind
// is_in may miss. An endpoint that rejects the area._ filter is tolerated: the
// samples are abandoned with a warning and the place margin query alone
// determines the place zones. Every other discovery error fails the scan, so a
// broken endpoint cannot silently drop the zones that affect every point.
func (r *Repository) discoverZoneIDs(ctx context.Context) ([]int64, error) {
	ids := make(map[int64]struct{})

	for _, point := range samplePoints(r.bbox, r.zoneGrid) {
		elements, err := r.query(ctx, r.zoneSampleQuery(point))
		if err != nil {
			if isUnsupportedAreaSelect(err) {
				r.logger.Warn("overpass: is_in area filter is not supported, using the place margin query only for zone discovery",
					"error", err)
				break
			}
			return nil, fmt.Errorf("overpass: discover zones at %s: %w", formatPoint(point), err)
		}
		if err := addRelationIDs(ids, elements); err != nil {
			return nil, fmt.Errorf("overpass: discover zones at %s: %w", formatPoint(point), err)
		}
	}

	// The place margin query runs even when the samples worked: the area
	// index behind is_in does not necessarily include place relations.
	elements, err := r.query(ctx, r.zoneMarginQuery())
	if err != nil {
		return nil, fmt.Errorf("overpass: discover place zones: %w", err)
	}
	if err := addRelationIDs(ids, elements); err != nil {
		return nil, fmt.Errorf("overpass: discover place zones: %w", err)
	}

	out := make([]int64, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// addRelationIDs decodes an out ids response and records every relation id.
// Elements of another type are ignored: out ids over a relation set returns
// relations, but a tolerant fake endpoint may not.
func addRelationIDs(set map[int64]struct{}, elements []json.RawMessage) error {
	for i, raw := range elements {
		el, err := decodeElement(raw)
		if err != nil {
			return fmt.Errorf("overpass: decode element %d: %w", i, err)
		}
		if el.Type == "relation" && el.ID > 0 {
			set[el.ID] = struct{}{}
		}
	}
	return nil
}

// isUnsupportedAreaSelect reports whether err looks like the endpoint rejected
// the documented area._ filter in the is_in query rather than failing for
// another reason.
//
// Overpass reports a rejected QL statement as a parse or static error that
// names the statement, either as an HTTP 400 body or as a remark on an HTTP
// 200 response; both end up in the error text, so this is a narrow pattern on
// that text. Anything else, including a timeout, a 5xx or a generic 4xx, is
// not tolerated: the scan fails instead of silently returning no zones.
func isUnsupportedAreaSelect(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "area._") {
		return false
	}
	for _, marker := range []string{"parse error", "static error", "syntax error", "unknown type"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// loadTranslationRelations reads the name-translation relations. It is a no-op
// when Config.Locale is empty, so an unconfigured repository never issues the
// global translation query.
func (r *Repository) loadTranslationRelations(ctx context.Context) ([]osmrepo.Relation, error) {
	if r.locale == "" {
		return nil, nil
	}

	elements, err := r.query(ctx, r.translationsQuery())
	if err != nil {
		return nil, err
	}

	relations := make([]osmrepo.Relation, 0, len(elements))
	for i, raw := range elements {
		el, err := decodeElement(raw)
		if err != nil {
			return nil, fmt.Errorf("overpass: decode element %d: %w", i, err)
		}
		if el.Type != "relation" {
			continue
		}
		rel := decodeRelationElement(el)
		kinds := osmrepo.ClassifyRelation(rel.Tags)
		if !kinds.Has(osmrepo.RelationTranslation) {
			continue
		}
		relations = append(relations, osmrepo.Relation{Object: rel, Kinds: kinds})
	}
	return relations, nil
}

// decodeRelationResponse splits one relation query response into the member
// ways and the relation candidates. The response holds the relations first and
// their member ways after them (out body, then way(r) out body geom), so every
// element is decoded before any relation is built.
func (r *Repository) decodeRelationResponse(elements []json.RawMessage) (relationWays, []*osm.Relation, error) {
	ways := make(relationWays)
	var candidates []*osm.Relation

	for i, raw := range elements {
		el, err := decodeElement(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("overpass: decode element %d: %w", i, err)
		}
		switch el.Type {
		case "way":
			way, ok := r.decodeGeometryWay(el)
			if !ok {
				continue
			}
			ways[way.ID] = way
		case "relation":
			candidates = append(candidates, decodeRelationElement(el))
		}
	}
	return ways, candidates, nil
}

// storePolygon records the assembled geometry of a relation for
// RelationPolygon.
func (r *Repository) storePolygon(id osm.RelationID, poly orb.MultiPolygon) {
	r.polysMu.Lock()
	r.polys[int64(id)] = poly
	r.polysMu.Unlock()
}

// buildRelationPolygon assembles a geometry relation's rings from its member
// ways. A relation without usable outer or inner ways, with a member way the
// response did not include, or with rings that do not close is logged and
// skipped.
func (r *Repository) buildRelationPolygon(rel *osm.Relation, ways relationWays) (orb.MultiPolygon, bool) {
	ringWays := 0
	for _, m := range rel.Members {
		if m.Type != osm.TypeWay || (m.Role != "outer" && m.Role != "inner") {
			continue
		}
		if _, ok := ways[osm.WayID(m.Ref)]; !ok {
			r.logger.Warn("overpass: skipping relation with a missing member way",
				"id", rel.ID, "way", m.Ref, "role", m.Role)
			return nil, false
		}
		ringWays++
	}
	if ringWays == 0 {
		r.logger.Warn("overpass: skipping relation without outer or inner ways", "id", rel.ID)
		return nil, false
	}

	poly, err := osmrepo.BuildPolygon(rel.Members, ways, r)
	if err != nil {
		r.logger.Warn("overpass: skipping relation with unusable geometry", "id", rel.ID, "error", err)
		return nil, false
	}
	if !hasPolygonRing(poly) {
		r.logger.Warn("overpass: skipping relation with an empty polygon", "id", rel.ID)
		return nil, false
	}
	return poly, true
}

// relationWays is the WayGetter over the member ways decoded from one relation
// query.
type relationWays map[osm.WayID]*osm.Way

// GetWay implements osmrepo.WayGetter. A member way the response did not
// include reports osmrepo.ErrNotFound.
func (w relationWays) GetWay(id osm.WayID) (*osm.Way, error) {
	way, ok := w[id]
	if !ok {
		return nil, osmrepo.ErrNotFound
	}
	return way, nil
}

// decodeGeometryWay assembles one member way from out body geom output. Unlike
// decodeWay it classifies nothing: every member way of a geometry relation may
// carry a ring. A way whose node ids do not line up with its geometry keeps the
// coordinates and drops the ids, because ring assembly only needs positions.
func (r *Repository) decodeGeometryWay(el element) (*osm.Way, bool) {
	if len(el.Geometry) < 2 {
		r.logger.Warn("overpass: skipping member way with fewer than 2 geometry points",
			"id", el.ID, "points", len(el.Geometry))
		return nil, false
	}

	nodeIDs := el.Nodes
	if len(nodeIDs) != len(el.Geometry) {
		nodeIDs = nil
	}

	nodes := make(osm.WayNodes, len(el.Geometry))
	for i, point := range el.Geometry {
		node := osm.WayNode{Lat: point.Lat, Lon: point.Lon}
		if nodeIDs != nil {
			node.ID = osm.NodeID(nodeIDs[i])
		}
		nodes[i] = node
	}

	return &osm.Way{
		ID:      osm.WayID(el.ID),
		Tags:    decodeTags(el.Tags),
		Nodes:   nodes,
		Visible: true,
	}, true
}

// decodeRelationElement assembles one relation from an Overpass element.
func decodeRelationElement(el element) *osm.Relation {
	return &osm.Relation{
		ID:      osm.RelationID(el.ID),
		Tags:    decodeTags(el.Tags),
		Members: decodeMembers(el.Members),
		Visible: true,
	}
}

// decodeMembers converts Overpass relation members into osm.Members. A member
// of an unknown type is dropped; way, node and relation members are kept in
// response order.
func decodeMembers(members []elementMember) osm.Members {
	if len(members) == 0 {
		return nil
	}
	out := make(osm.Members, 0, len(members))
	for _, m := range members {
		switch osm.Type(m.Type) {
		case osm.TypeNode, osm.TypeWay, osm.TypeRelation:
			out = append(out, osm.Member{
				Type: osm.Type(m.Type),
				Ref:  m.Ref,
				Role: m.Role,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeRelations merges the geometry and translation streams by id, ascending.
// A relation present in both is yielded once: the geometry object is kept and
// the kinds are OR-ed, so every role the two representations report survives.
func mergeRelations(geometry, translations []osmrepo.Relation) []osmrepo.Relation {
	sort.Slice(geometry, func(i, j int) bool { return geometry[i].Object.ID < geometry[j].Object.ID })
	sort.Slice(translations, func(i, j int) bool { return translations[i].Object.ID < translations[j].Object.ID })

	merged := make([]osmrepo.Relation, 0, len(geometry)+len(translations))
	i, j := 0, 0
	for i < len(geometry) || j < len(translations) {
		switch {
		case j >= len(translations) || (i < len(geometry) && geometry[i].Object.ID < translations[j].Object.ID):
			merged = append(merged, geometry[i])
			i++
		case i >= len(geometry) || translations[j].Object.ID < geometry[i].Object.ID:
			merged = append(merged, translations[j])
			j++
		default:
			rel := geometry[i]
			rel.Kinds |= translations[j].Kinds
			merged = append(merged, rel)
			i++
			j++
		}
	}
	return merged
}

// hasPolygonRing reports whether mp has at least one non-empty ring.
func hasPolygonRing(mp orb.MultiPolygon) bool {
	for _, poly := range mp {
		for _, ring := range poly {
			if len(ring) > 0 {
				return true
			}
		}
	}
	return false
}
