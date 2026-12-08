package overpass

import (
	"context"
	"fmt"
	"iter"
	"regexp"
	"sort"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// localePattern is the shape of a safe OSM locale key. Config.Locale is
// embedded in a tag key in the translation query, so anything that could
// escape the key is rejected in New.
var localePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// IterRelations implements osmrepo.Repository. It yields the classified
// geometry relations the generator consumes and, when Config.Locale is set,
// the name-translation relations, ascending by relation id and at most once
// per id.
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

// RelationPolygon implements osmrepo.Repository. It returns the geometry
// assembled for a relation by the relation scan. Translation relations and
// unknown ids report osmrepo.ErrNotFound.
//
// Every call returns a copy. The generator simplifies zone polygons in place
// (simplify.DouglasPeucker rewrites the ring buffers), and the scan is cached
// and replayed for the parse pass, so handing out the stored slices would let
// the fill-cache pass mutate the geometry the parse pass sees. A copy also
// makes concurrent worker calls independent.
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
// into one id-ordered slice.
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

	ways := make(relationWays)
	var candidates []*osm.Relation

	for i, raw := range elements {
		el, err := decodeElement(raw)
		if err != nil {
			return nil, fmt.Errorf("overpass: decode element %d: %w", i, err)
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
		r.polysMu.Lock()
		r.polys[int64(rel.ID)] = poly
		r.polysMu.Unlock()

		relations = append(relations, osmrepo.Relation{Object: rel, Kinds: kinds})
	}
	return relations, nil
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
