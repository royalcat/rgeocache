package osmrepo

import (
	"iter"
	"log/slog"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// Projector adapts a source-native RawRepository to the projected Repository
// the generator consumes. It reads each raw stream exactly once and projects
// the objects on the fly; the generator's merge supplies the concurrency
// between address points and way features.
type Projector struct {
	raw    RawRepository
	locale string
}

// NewProjector wraps raw as a projected repository. locale selects the
// name:<locale> tag projected into LocalizedNames; the empty locale projects
// only official names.
func NewProjector(raw RawRepository, locale string) *Projector {
	return &Projector{raw: raw, locale: locale}
}

var (
	_ Repository   = (*Projector)(nil)
	_ NodeResolver = (*Projector)(nil)
)

// IterAddressPoints projects the raw address nodes. The raw repository already
// filters them to addressable buildings, so every yielded node becomes a point.
func (p *Projector) IterAddressPoints() iter.Seq2[AddressPoint, error] {
	return func(yield func(AddressPoint, error) bool) {
		for node, err := range p.raw.IterAddressNodes() {
			if err != nil {
				yield(AddressPoint{}, err)
				return
			}
			if node == nil {
				continue
			}
			if !yield(p.projectAddressNode(node), nil) {
				return
			}
		}
	}
}

// projectAddressNode projects one raw address node.
func (p *Projector) projectAddressNode(node *osm.Node) AddressPoint {
	return AddressPoint{
		Lon:         node.Lon,
		Lat:         node.Lat,
		Name:        LocalizedNamesFromTags(node.Tags, "name", p.locale),
		Street:      LocalizedNamesFromTags(node.Tags, "addr:street", p.locale),
		HouseNumber: node.Tags.Find("addr:housenumber"),
		City:        LocalizedNamesFromTags(node.Tags, "addr:city", p.locale),
	}
}

// IterWayFeatures projects the raw classified ways into road and building
// features. A road keeps its graph class and direction; a way building keeps
// its node ring for the generator to resolve and centroid.
func (p *Projector) IterWayFeatures() iter.Seq2[WayFeature, error] {
	return func(yield func(WayFeature, error) bool) {
		for way, err := range p.raw.IterWays() {
			if err != nil {
				yield(WayFeature{}, err)
				return
			}
			if way.Object == nil {
				continue
			}

			feature := WayFeature{ID: int64(way.Object.ID)}
			switch way.Kind {
			case WayRoad:
				feature.Road = p.projectRoad(way.Object)
			case WayBuilding:
				feature.Building = p.projectWayBuilding(way.Object)
			}
			if !yield(feature, nil) {
				return
			}
		}
	}
}

// projectRoad projects one raw road way.
func (p *Projector) projectRoad(way *osm.Way) *Road {
	class, ok := HighwayClass(way.Tags)
	if !ok {
		return nil
	}
	return &Road{
		ID:     int64(way.ID),
		Nodes:  projectRoadNodes(way.Nodes),
		Ref:    way.Tags.Find("ref"),
		Name:   LocalizedNamesFromTags(way.Tags, "name", p.locale),
		Street: LocalizedNamesFromTags(way.Tags, "addr:street", p.locale),
		City:   LocalizedNamesFromTags(way.Tags, "addr:city", p.locale),
		Class:  class,
		Oneway: OnewayDirection(way.Tags),
	}
}

// projectWayBuilding projects one raw way building. The ring is not assembled
// here: its node coordinates may still need the transitional NodeResolver.
func (p *Projector) projectWayBuilding(way *osm.Way) *Building {
	return &Building{
		ID:          int64(way.ID),
		WayNodes:    projectRoadNodes(way.Nodes),
		Name:        LocalizedNamesFromTags(way.Tags, "name", p.locale),
		Street:      LocalizedNamesFromTags(way.Tags, "addr:street", p.locale),
		HouseNumber: way.Tags.Find("addr:housenumber"),
		City:        LocalizedNamesFromTags(way.Tags, "addr:city", p.locale),
	}
}

// projectRoadNodes copies way nodes into the domain record. Nodes that already
// carry coordinates are marked found; the rest keep their id for the
// generator's transitional resolver.
func projectRoadNodes(nodes osm.WayNodes) []RoadNode {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]RoadNode, len(nodes))
	for i, node := range nodes {
		projected := RoadNode{ID: node.ID}
		if node.Lat != 0 && node.Lon != 0 {
			projected.Lon = node.Lon
			projected.Lat = node.Lat
			projected.Found = true
		}
		out[i] = projected
	}
	return out
}

// IterRelationFeatures projects the raw geometry relations. The relation
// polygon is assembled once and shared by the building and area records. A
// zone-only relation carries no building or area, but is still yielded so the
// generator keeps the same seen and duplicate counts.
func (p *Projector) IterRelationFeatures() iter.Seq2[RelationFeature, error] {
	return func(yield func(RelationFeature, error) bool) {
		for rel, err := range p.raw.IterRelations() {
			if err != nil {
				yield(RelationFeature{}, err)
				return
			}
			if rel.Object == nil {
				continue
			}

			feature := RelationFeature{ID: int64(rel.Object.ID)}
			hasBuilding := rel.Kinds.Has(RelationBuilding)
			hasArea := rel.Kinds.Has(RelationArea)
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
				poly, err = p.raw.RelationPolygon(rel.Object)
				if err != nil {
					slog.Default().Error("Error building polygon",
						"type", "relation", "id", rel.Object.ID, "error", err.Error())
					poly = nil
				}
			}

			if hasBuilding {
				feature.Building = p.projectRelationBuilding(rel.Object, poly)
			}
			if hasArea {
				feature.Area = p.projectArea(rel.Object, poly)
			}
			if !yield(feature, nil) {
				return
			}
		}
	}
}

// projectRelationBuilding projects one raw building relation. The generator's
// relation-building path only produced points for multipolygon relations; a
// boundary relation with address tags classifies as a building in the source
// but carries no polygon here, so it produces no points.
func (p *Projector) projectRelationBuilding(rel *osm.Relation, poly orb.MultiPolygon) *Building {
	building := &Building{
		ID:          int64(rel.ID),
		Name:        LocalizedNamesFromTags(rel.Tags, "name", p.locale),
		Street:      LocalizedNamesFromTags(rel.Tags, "addr:street", p.locale),
		HouseNumber: rel.Tags.Find("addr:housenumber"),
		City:        LocalizedNamesFromTags(rel.Tags, "addr:city", p.locale),
	}
	if rel.Tags.Find("type") == "multipolygon" {
		building.Polygon = poly
	}
	return building
}

// projectArea projects one raw fillable area relation. A polygon that could not
// be assembled stays nil; the generator then produces no area points, matching
// the source's per-object skip.
func (p *Projector) projectArea(rel *osm.Relation, poly orb.MultiPolygon) *Area {
	return &Area{
		ID:      int64(rel.ID),
		Kind:    AreaKindFromTags(rel.Tags),
		Polygon: poly,
		Name:    LocalizedNamesFromTags(rel.Tags, "name", p.locale),
		City:    LocalizedNamesFromTags(rel.Tags, "addr:city", p.locale),
	}
}

// IterZones delegates the zone stream. The raw sources already fill Zone.Names
// from their own locale.
func (p *Projector) IterZones() iter.Seq2[Zone, error] {
	return p.raw.IterZones()
}

// IterTranslations delegates the name-translation stream.
func (p *Projector) IterTranslations() iter.Seq2[NameTranslation, error] {
	return p.raw.IterTranslations()
}

// NodeCoords forwards the transitional node resolver to the raw repository.
func (p *Projector) NodeCoords(ids []osm.NodeID, dst []NodeCoord) error {
	return p.raw.NodeCoords(ids, dst)
}

// Counts reports the raw repository's stream counts.
func (p *Projector) Counts() Counts { return p.raw.Counts() }

// PlanTiles delegates tile planning to the raw repository.
func (p *Projector) PlanTiles(opts TileOptions) ([]Tile, error) { return p.raw.PlanTiles(opts) }

// Metadata reports the raw repository's metadata.
func (p *Projector) Metadata() Metadata { return p.raw.Metadata() }

// Stats reports the raw repository's node coordinate cache counters.
func (p *Projector) Stats() CoordCacheStats { return p.raw.Stats() }

// Close closes the raw repository.
func (p *Projector) Close() error { return p.raw.Close() }
