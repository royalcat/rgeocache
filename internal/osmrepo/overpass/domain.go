package overpass

import (
	"iter"
	"log/slog"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Repository implements both the source-native osmrepo.RawRepository and the
// projected osmrepo.Repository. The projected streams apply the shared
// osmrepo projection helpers to the same raw streams, so generation does not
// need the adapter. The raw methods stay for --plan-tiles and the transitional
// RawRepository interface.
//
// Every projected stream reads its raw stream once. Overpass ways carry their
// coordinates, so no way node is resolved through the transitional
// NodeResolver.
var (
	_ osmrepo.RawRepository = (*Repository)(nil)
	_ osmrepo.Repository    = (*Repository)(nil)
)

// IterAddressPoints projects the address-node stream into address points. The
// raw stream already filters to addressable buildings, so every node becomes a
// point.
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

// IterWayFeatures projects the classified way stream once into road and
// building features, in way id order. Overpass ways carry their coordinates,
// so the projected road nodes are already resolved and a way building keeps its
// coordinate ring for the generator to centroid.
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

// IterRelationFeatures projects the geometry relation stream once into relation
// features, in relation id order. The geometry the relation scan already
// assembled and recorded is copied once through RelationPolygon and shared by
// the building and area records. A zone-only relation carries neither pointer
// but is still yielded so the generator keeps the same seen and duplicate
// counts. Both pointers are set when a relation is both a building and an area;
// the generator applies its own precedence between them.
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
