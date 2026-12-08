package overpass

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"sort"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// element is the subset of an Overpass JSON element this phase consumes. A
// node carries lat/lon; a way carries its node ids and, because every way query
// asks for geometry, one lat/lon pair per node.
type element struct {
	Type     string            `json:"type"`
	ID       int64             `json:"id"`
	Lat      float64           `json:"lat"`
	Lon      float64           `json:"lon"`
	Nodes    []int64           `json:"nodes"`
	Geometry []geometryPoint   `json:"geometry"`
	Tags     map[string]string `json:"tags"`
}

// geometryPoint is one coordinate of a way's geometry.
type geometryPoint struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// IterAddressNodes yields the addressable nodes inside the configured bbox, in
// the response order (ascending object id). The address condition is checked
// again after decoding, so an element that does not satisfy it is skipped even
// if the endpoint returns it.
func (r *Repository) IterAddressNodes() iter.Seq2[*osm.Node, error] {
	return func(yield func(*osm.Node, error) bool) {
		elements, err := r.query(context.Background(), r.addressNodesQuery())
		if err != nil {
			yield(nil, err)
			return
		}

		for i, raw := range elements {
			el, err := decodeElement(raw)
			if err != nil {
				yield(nil, fmt.Errorf("overpass: decode element %d: %w", i, err))
				return
			}
			if el.Type != "node" {
				continue
			}
			tags := decodeTags(el.Tags)
			if !osmrepo.IsAddressBuilding(tags) {
				continue
			}
			node := &osm.Node{
				ID:      osm.NodeID(el.ID),
				Lat:     el.Lat,
				Lon:     el.Lon,
				Visible: true,
				Tags:    tags,
			}
			if !yield(node, nil) {
				return
			}
		}
	}
}

// IterWays yields the classified ways inside the configured bbox, in the
// response order (ascending object id). A way whose tags classify as neither a
// road nor an addressable building is skipped.
//
// A single malformed way is logged and skipped; HTTP and response-level errors
// end the iteration and are yielded as the second value.
func (r *Repository) IterWays() iter.Seq2[osmrepo.Way, error] {
	return func(yield func(osmrepo.Way, error) bool) {
		elements, err := r.query(context.Background(), r.waysQuery())
		if err != nil {
			yield(osmrepo.Way{}, err)
			return
		}

		for i, raw := range elements {
			el, err := decodeElement(raw)
			if err != nil {
				yield(osmrepo.Way{}, fmt.Errorf("overpass: decode element %d: %w", i, err))
				return
			}
			if el.Type != "way" {
				continue
			}
			way, kind, ok := r.decodeWay(el)
			if !ok {
				continue
			}
			if !yield(osmrepo.Way{Object: way, Kind: kind}, nil) {
				return
			}
		}
	}
}

// IterRelations yields no objects: relations are not read in this phase.
func (r *Repository) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	return func(_ func(osmrepo.Relation, error) bool) {}
}

// RelationPolygon reports osmrepo.ErrNotFound: relations are not read in this
// phase, so no geometry is recorded.
func (r *Repository) RelationPolygon(_ *osm.Relation) (orb.MultiPolygon, error) {
	return nil, osmrepo.ErrNotFound
}

// decodeElement decodes one raw Overpass element.
func decodeElement(raw json.RawMessage) (element, error) {
	var el element
	if err := json.Unmarshal(raw, &el); err != nil {
		return element{}, err
	}
	return el, nil
}

// decodeTags converts an Overpass tags object into osm.Tags, sorted by key so
// that every response produces the same slice.
func decodeTags(values map[string]string) osm.Tags {
	if len(values) == 0 {
		return nil
	}
	tags := make(osm.Tags, 0, len(values))
	for key, value := range values {
		tags = append(tags, osm.Tag{Key: key, Value: value})
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].Key < tags[j].Key })
	return tags
}

// decodeWay classifies and assembles one way. The second result is the way's
// role; ok is false for ways the generator ignores or cannot use.
//
// A strict way (a cached highway) whose geometry does not line up with its node
// list is rejected so a shifted id cannot corrupt the road graph. A building
// keeps its coordinates and drops the ids instead: the generator's building
// path only uses coordinates. A way with fewer than two geometry points cannot
// describe a line or ring and is skipped for both kinds.
func (r *Repository) decodeWay(el element) (*osm.Way, osmrepo.WayKind, bool) {
	tags := decodeTags(el.Tags)
	kind, ok := osmrepo.ClassifyWay(tags)
	if !ok {
		return nil, 0, false
	}
	if len(el.Geometry) < 2 {
		r.logger.Warn("overpass: skipping way with fewer than 2 geometry points",
			"id", el.ID, "points", len(el.Geometry))
		return nil, 0, false
	}

	nodeIDs := el.Nodes
	if len(nodeIDs) != len(el.Geometry) {
		if kind == osmrepo.WayRoad {
			r.logger.Warn("overpass: skipping road way whose node ids do not match its geometry",
				"id", el.ID, "nodes", len(nodeIDs), "vertices", len(el.Geometry))
			return nil, 0, false
		}
		r.logger.Warn("overpass: way node ids do not match its geometry, using coordinates only",
			"id", el.ID, "nodes", len(nodeIDs), "vertices", len(el.Geometry))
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
		Tags:    tags,
		Nodes:   nodes,
		Visible: true,
	}, kind, true
}
