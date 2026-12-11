package osmrepo

import (
	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// The projection helpers turn one raw OSM object into the domain record the
// generator consumes. They are the single definition of that mapping: Projector
// applies them to the source-native streams, and a source that can classify and
// yield domain records itself (the PBF, Postpass and Overpass repositories)
// applies the same functions to its own objects, so both paths produce
// identical records.

// ProjectAddressPoint projects one raw address node. The raw source already
// filters to addressable buildings, so every node becomes a point.
func ProjectAddressPoint(node *osm.Node, locale string) AddressPoint {
	return AddressPoint{
		Lon:         node.Lon,
		Lat:         node.Lat,
		Name:        LocalizedNamesFromTags(node.Tags, "name", locale),
		Street:      LocalizedNamesFromTags(node.Tags, "addr:street", locale),
		HouseNumber: node.Tags.Find("addr:housenumber"),
		City:        LocalizedNamesFromTags(node.Tags, "addr:city", locale),
	}
}

// ProjectRoad projects one raw road way. It returns nil for a highway value the
// cache does not keep, matching the generator's original skip.
func ProjectRoad(way *osm.Way, locale string) *Road {
	class, ok := HighwayClass(way.Tags)
	if !ok {
		return nil
	}
	return &Road{
		ID:     int64(way.ID),
		Nodes:  ProjectRoadNodes(way.Nodes),
		Ref:    way.Tags.Find("ref"),
		Name:   LocalizedNamesFromTags(way.Tags, "name", locale),
		Street: LocalizedNamesFromTags(way.Tags, "addr:street", locale),
		City:   LocalizedNamesFromTags(way.Tags, "addr:city", locale),
		Class:  class,
		Oneway: OnewayDirection(way.Tags),
	}
}

// ProjectWayBuilding projects one raw way building. The ring is not assembled
// here: its node coordinates may still need the NodeResolver.
func ProjectWayBuilding(way *osm.Way, locale string) *Building {
	return &Building{
		ID:          int64(way.ID),
		WayNodes:    ProjectRoadNodes(way.Nodes),
		Name:        LocalizedNamesFromTags(way.Tags, "name", locale),
		Street:      LocalizedNamesFromTags(way.Tags, "addr:street", locale),
		HouseNumber: way.Tags.Find("addr:housenumber"),
		City:        LocalizedNamesFromTags(way.Tags, "addr:city", locale),
	}
}

// ProjectRoadNodes copies way nodes into the domain record. Nodes that already
// carry coordinates are marked found; the rest keep their id for the
// generator's NodeResolver.
func ProjectRoadNodes(nodes osm.WayNodes) []RoadNode {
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

// ProjectRelationBuilding projects one raw building relation. The generator's
// relation-building path only produced points for multipolygon relations; a
// boundary relation with address tags classifies as a building in the source
// but carries no polygon here, so it produces no points.
func ProjectRelationBuilding(rel *osm.Relation, poly orb.MultiPolygon, locale string) *Building {
	building := &Building{
		ID:          int64(rel.ID),
		Name:        LocalizedNamesFromTags(rel.Tags, "name", locale),
		Street:      LocalizedNamesFromTags(rel.Tags, "addr:street", locale),
		HouseNumber: rel.Tags.Find("addr:housenumber"),
		City:        LocalizedNamesFromTags(rel.Tags, "addr:city", locale),
	}
	if rel.Tags.Find("type") == "multipolygon" {
		building.Polygon = poly
	}
	return building
}

// ProjectArea projects one raw fillable area relation. A polygon that could not
// be assembled stays nil; the generator then produces no area points, matching
// the source's per-object skip.
func ProjectArea(rel *osm.Relation, poly orb.MultiPolygon, locale string) *Area {
	return &Area{
		ID:      int64(rel.ID),
		Kind:    AreaKindFromTags(rel.Tags),
		Polygon: poly,
		Name:    LocalizedNamesFromTags(rel.Tags, "name", locale),
		City:    LocalizedNamesFromTags(rel.Tags, "addr:city", locale),
	}
}
