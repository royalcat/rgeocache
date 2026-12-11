package pbf

import (
	"iter"
	"log/slog"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Repository implements the projected osmrepo.Repository natively: it applies
// the same classification and projection rules as osmrepo.Projector directly to
// the database streams, so generation does not need the adapter. The raw
// methods stay for --plan-tiles and for sources that still go through the
// adapter (Postpass, Overpass).
var (
	_ osmrepo.Repository   = (*Repository)(nil)
	_ osmrepo.NodeResolver = (*Repository)(nil)
)

// IterAddressPoints projects the raw address-node stream into address points.
func (r *Repository) IterAddressPoints() iter.Seq2[osmrepo.AddressPoint, error] {
	return func(yield func(osmrepo.AddressPoint, error) bool) {
		for node, err := range r.IterAddressNodes() {
			if err != nil {
				yield(osmrepo.AddressPoint{}, err)
				return
			}
			if node == nil {
				continue
			}
			if !yield(osmrepo.ProjectAddressPoint(node, r.locale), nil) {
				return
			}
		}
	}
}

// IterWayFeatures projects the raw classified way stream once into road and
// building features, in way id order.
func (r *Repository) IterWayFeatures() iter.Seq2[osmrepo.WayFeature, error] {
	return func(yield func(osmrepo.WayFeature, error) bool) {
		for way, err := range r.IterWays() {
			if err != nil {
				yield(osmrepo.WayFeature{}, err)
				return
			}
			if way.Object == nil {
				continue
			}

			feature := osmrepo.WayFeature{ID: int64(way.Object.ID)}
			switch way.Kind {
			case osmrepo.WayRoad:
				feature.Road = osmrepo.ProjectRoad(way.Object, r.locale)
			case osmrepo.WayBuilding:
				feature.Building = osmrepo.ProjectWayBuilding(way.Object, r.locale)
			}
			if !yield(feature, nil) {
				return
			}
		}
	}
}

// IterRelationFeatures projects the raw classified geometry relations once into
// relation features, in relation id order. The polygon is assembled once and
// shared by the building and area records; a zone-only relation carries neither
// pointer but is still yielded so the generator keeps the same seen and
// duplicate counts.
//
// Assembly runs in this single-threaded iterator, exactly where the Projector
// did it before the native stream: on the London extract 86 geometry relations
// take ~0.3 s, dominated by the lazy block decode GetWay needs for member ways,
// not by the ring assembly. Moving it into the generator's relation workers
// would change the projected contract (features currently carry their assembled
// polygon) and is therefore a separate step.
func (r *Repository) IterRelationFeatures() iter.Seq2[osmrepo.RelationFeature, error] {
	return func(yield func(osmrepo.RelationFeature, error) bool) {
		for rel, err := range r.IterRelations() {
			if err != nil {
				yield(osmrepo.RelationFeature{}, err)
				return
			}
			if rel.Object == nil {
				continue
			}

			feature := osmrepo.RelationFeature{ID: int64(rel.Object.ID)}
			hasBuilding := rel.Kinds.Has(osmrepo.RelationBuilding)
			hasArea := rel.Kinds.Has(osmrepo.RelationArea)
			if !hasBuilding && !hasArea {
				// A zone-only relation has no projected feature; it is still
				// yielded so the generator sees and counts it.
				if !yield(feature, nil) {
					return
				}
				continue
			}

			// A building relation only produced points when it was a
			// multipolygon, so a boundary building needs no geometry at all.
			var poly orb.MultiPolygon
			if hasArea || rel.Object.Tags.Find("type") == "multipolygon" {
				poly, err = r.RelationPolygon(rel.Object)
				if err != nil {
					slog.Default().Error("Error building polygon",
						"type", "relation", "id", rel.Object.ID, "error", err.Error())
					poly = nil
				}
			}

			if hasBuilding {
				feature.Building = osmrepo.ProjectRelationBuilding(rel.Object, poly, r.locale)
			}
			if hasArea {
				feature.Area = osmrepo.ProjectArea(rel.Object, poly, r.locale)
			}
			if !yield(feature, nil) {
				return
			}
		}
	}
}
