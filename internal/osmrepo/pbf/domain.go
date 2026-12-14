package pbf

import (
	"iter"
	"log/slog"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Repository implements the osmrepo.Repository domain streams natively: it
// applies the shared classification and projection rules directly to the
// database streams, so generation never materializes a raw object stream.
//
// A PBF way may only name its nodes, so the repository also implements
// osmrepo.NodeResolver for the generator's parallel coordinate resolution.
var (
	_ osmrepo.Repository   = (*Repository)(nil)
	_ osmrepo.NodeResolver = (*Repository)(nil)
)

// IterAddressPoints projects the address-node stream into address points.
func (r *Repository) IterAddressPoints() iter.Seq2[osmrepo.AddressPoint, error] {
	return func(yield func(osmrepo.AddressPoint, error) bool) {
		for node, err := range r.iterAddressNodes() {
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
// building features, in way id order. It also fills the relation member way
// cache, so the later relation-feature pass can assemble polygons from ways
// this scan already decoded.
func (r *Repository) IterWayFeatures() iter.Seq2[osmrepo.WayFeature, error] {
	return func(yield func(osmrepo.WayFeature, error) bool) {
		if err := r.ensureRelationIndex(); err != nil {
			yield(osmrepo.WayFeature{}, err)
			return
		}
		for way, err := range r.iterWays() {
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

// IterRelationFeatures replays the classified relation index into relation
// features, in relation id order. The polygon is assembled once and shared by
// the building and area records; a zone-only relation carries neither pointer
// but is still yielded so the generator keeps the same seen and duplicate
// counts. Member ways already seen by IterWayFeatures are served from the way
// cache, and polygons already assembled by IterZones are reused.
func (r *Repository) IterRelationFeatures() iter.Seq2[osmrepo.RelationFeature, error] {
	return func(yield func(osmrepo.RelationFeature, error) bool) {
		if err := r.ensureRelationIndex(); err != nil {
			yield(osmrepo.RelationFeature{}, err)
			return
		}
		for _, rel := range r.features {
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
			var (
				poly orb.MultiPolygon
				err  error
			)
			if hasArea || rel.Object.Tags.Find("type") == "multipolygon" {
				poly, err = r.relationPolygon(rel.Object)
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

// IterZones replays the zone part of the relation index, in relation id order,
// with polygons assembled from the member ways. A zone whose polygon cannot be
// assembled is logged and skipped; an assembled polygon is cached for a later
// relation-feature pass on the same relation.
func (r *Repository) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(yield func(osmrepo.Zone, error) bool) {
		if err := r.ensureRelationIndex(); err != nil {
			yield(osmrepo.Zone{}, err)
			return
		}
		for _, zone := range r.zones {
			rel := zone.relation
			poly, err := r.relationPolygon(rel)
			if err != nil {
				slog.Default().Warn("skipping zone with unusable geometry",
					"id", rel.ID, "name", rel.Tags.Find("name"), "error", err)
				continue
			}
			if !yield(osmrepo.Zone{
				ID:      int64(rel.ID),
				Kind:    zone.kind,
				Names:   osmrepo.LocalizedNamesFromTags(rel.Tags, "name", r.locale),
				Polygon: poly,
			}, nil) {
				return
			}
		}
	}
}

// IterTranslations replays the translation part of the relation index, in
// relation id order. An empty locale yields an empty stream without scanning
// the database or building the index.
func (r *Repository) IterTranslations() iter.Seq2[osmrepo.NameTranslation, error] {
	return func(yield func(osmrepo.NameTranslation, error) bool) {
		if r.locale == "" {
			return
		}
		if err := r.ensureRelationIndex(); err != nil {
			yield(osmrepo.NameTranslation{}, err)
			return
		}
		for _, translation := range r.translations {
			if !yield(translation, nil) {
				return
			}
		}
	}
}
