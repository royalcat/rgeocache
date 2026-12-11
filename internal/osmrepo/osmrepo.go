// Package osmrepo defines the classified OSM repository the generator reads.
// The PBF implementation lives in osmrepo/pbf; other sources (prepared exports,
// Postpass, ...) can implement the same raw interface and share the Projector
// that turns raw OSM objects into the generator's domain records.
//
// RawRepository is the source-native stream: every source applies the same
// classification rules (ClassifyWay, ClassifyRelation, ClassifyZone) and yields
// only the objects the generator consumes, tagged with their kind. Repository is
// the projected stream the generator consumes: typed address points, roads,
// buildings and areas with their names already split into official and
// localized forms. The PBF, Postpass and Overpass sources implement both
// natively; Projector adapts a source that only implements the raw interface.
package osmrepo

import (
	"errors"
	"iter"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// ErrNotFound reports that an object is not present in the repository.
var ErrNotFound = errors.New("osm object not found")

// Repository is the projected OSM stream consumed by the generator.
type Repository interface {
	// IterAddressPoints yields addressable address nodes, in source order.
	IterAddressPoints() iter.Seq2[AddressPoint, error]
	// IterWayFeatures yields the classified ways the generator consumes, in
	// source order. Each feature is a road or a way building.
	IterWayFeatures() iter.Seq2[WayFeature, error]
	// IterRelationFeatures yields the classified geometry relations, in source
	// order. Each feature is a relation building, an area, or both; a zone-only
	// relation carries neither pointer. Name translations are a separate stream
	// in IterTranslations.
	IterRelationFeatures() iter.Seq2[RelationFeature, error]
	// IterZones yields the boundary and place zones the border trees and the
	// zone output consume, in source order, with their assembled polygons.
	IterZones() iter.Seq2[Zone, error]
	// IterTranslations yields the name translations carried by associatedStreet
	// and route relations, in source order. It is a required operation; a
	// repository with no locale configured returns an empty stream.
	IterTranslations() iter.Seq2[NameTranslation, error]

	// Counts reports approximate stream sizes. They are used for progress
	// output and may be overestimates or zero.
	Counts() Counts
	// PlanTiles splits the repository's configured area into independently
	// generatable tiles; see TilePlanner.
	PlanTiles(TileOptions) ([]Tile, error)
	// Metadata describes the data the repository serves.
	Metadata() Metadata
	// Stats reports the counters of the node coordinate cache, if any.
	Stats() CoordCacheStats
	Close() error
}

// NodeResolver resolves locations for the way nodes a projected stream leaves
// unresolved. It is transitional: the PBF source resolves them through it,
// Postpass and Overpass ways carry every coordinate themselves, and the raw
// adapter forwards it to the raw repository.
type NodeResolver interface {
	// NodeCoords resolves the locations of ids into dst. dst must have room
	// for every id. A missing node has Found == false and is not an error by
	// itself.
	NodeCoords(ids []osm.NodeID, dst []NodeCoord) error
}

// RawRepository is the source-native classified OSM stream. The PBF, Postpass
// and Overpass sources implement it directly, and each also implements the
// projected Repository natively; Projector remains for a source that only
// implements this raw interface.
type RawRepository interface {
	// IterAddressNodes yields nodes that classify as address buildings, in
	// source order.
	IterAddressNodes() iter.Seq2[*osm.Node, error]
	// IterWays yields the relevant ways, in source order.
	IterWays() iter.Seq2[Way, error]
	// IterRelations yields the relevant geometry relations, in source order.
	// Name translations are a separate stream in IterTranslations.
	IterRelations() iter.Seq2[Relation, error]
	// IterZones yields the boundary and place zones the border trees and the
	// zone output consume, in source order, with their assembled polygons.
	IterZones() iter.Seq2[Zone, error]
	// IterTranslations yields the name translations carried by associatedStreet
	// and route relations, in source order. It is a required operation; a
	// repository with no locale configured returns an empty stream.
	IterTranslations() iter.Seq2[NameTranslation, error]

	// RelationPolygon returns the geometry of a relation yielded by
	// IterRelations. Zones carry their polygon in Zone.Polygon instead.
	RelationPolygon(rel *osm.Relation) (orb.MultiPolygon, error)
	// NodeCoords resolves the locations of ids into dst. dst must have room
	// for every id. A missing node has Found == false and is not an error by
	// itself.
	NodeCoords(ids []osm.NodeID, dst []NodeCoord) error

	// Counts reports approximate stream sizes. They are used for progress
	// output and may be overestimates or zero.
	Counts() Counts
	// PlanTiles splits the repository's configured area into independently
	// generatable tiles; see TilePlanner.
	PlanTiles(TileOptions) ([]Tile, error)
	// Metadata describes the data the repository serves.
	Metadata() Metadata
	// Stats reports the counters of the node coordinate cache, if any.
	Stats() CoordCacheStats
	Close() error
}

// WayKind is the role a way plays in the cache.
type WayKind uint8

const (
	// WayRoad is a way on the cached road network.
	WayRoad WayKind = iota
	// WayBuilding is an addressable building drawn as a way.
	WayBuilding
)

// Way is one classified way.
type Way struct {
	Object *osm.Way
	Kind   WayKind
}

// RelationKind is one role a relation plays in the cache. A relation can carry
// several roles at once (an administrative boundary that is also a protected
// area, for instance); the generator applies its own precedence between them.
type RelationKind uint8

const (
	// RelationZone is a boundary or place whose polygon feeds the border
	// trees (region or settlement). The generator consumes zones from
	// IterZones; on a relation this bit only classifies the source object.
	RelationZone RelationKind = 1 << iota
	// RelationBuilding is an addressable multipolygon building.
	RelationBuilding
	// RelationArea is an industrial/quarry or protected area that is filled
	// with sparse points.
	RelationArea
)

// RelationKinds is a bitset of RelationKind values.
type RelationKinds uint8

// Has reports whether kind is set.
func (k RelationKinds) Has(kind RelationKind) bool { return uint8(k)&uint8(kind) != 0 }

// Relation is one classified relation.
type Relation struct {
	Object *osm.Relation
	Kinds  RelationKinds
}

// NameTranslation is one official -> localized name pair.
type NameTranslation struct {
	Official  string
	Localized string
}

// LocalizedPair returns the name translation carried by tags for locale. The
// official name is the name tag, the localized one is name:<locale>; both must
// be present and different. An empty locale, or a missing or identical pair,
// reports false.
func LocalizedPair(tags osm.Tags, locale string) (NameTranslation, bool) {
	if locale == "" {
		return NameTranslation{}, false
	}
	official := tags.Find("name")
	localized := tags.Find("name:" + locale)
	if official == "" || localized == "" || official == localized {
		return NameTranslation{}, false
	}
	return NameTranslation{Official: official, Localized: localized}, true
}

// ZoneKind is the role a zone relation plays in the cache.
type ZoneKind uint8

const (
	// ZoneCountry is an admin_level=2 boundary. It produces a country zone
	// but is not indexed in a border tree.
	ZoneCountry ZoneKind = iota
	// ZoneRegion is an admin_level=4 boundary. It feeds the region border
	// tree and produces a region zone.
	ZoneRegion
	// ZonePlace is a settlement place polygon. It feeds the place border
	// tree and produces no zone.
	ZonePlace
)

// Zone is one classified boundary or place relation with its assembled
// polygon. Names carries the source's name and name:<locale> tags so the
// generator can localize the zone exactly as it localizes relation output.
type Zone struct {
	ID      int64
	Kind    ZoneKind
	Names   LocalizedNames
	Polygon orb.MultiPolygon
}

// ClassifyZone returns the zone role of a relation's tags. Only boundary and
// multipolygon relations can be zones. Administrative levels take precedence
// over a settlement place tag, matching the generator's original order.
func ClassifyZone(tags osm.Tags) (ZoneKind, bool) {
	switch tags.Find("type") {
	case "boundary", "multipolygon":
	default:
		return 0, false
	}

	switch tags.Find("admin_level") {
	case "2":
		return ZoneCountry, true
	case "4":
		return ZoneRegion, true
	}

	switch tags.Find("place") {
	case "city", "town", "village", "hamlet", "isolated_dwelling", "farm":
		return ZonePlace, true
	}

	return 0, false
}

// Counts are the approximate sizes of the classified streams. They feed
// progress output and tile planning.
type Counts struct {
	AddressNodes         int64
	RoadWays             int64
	BuildingWays         int64
	ZoneRelations        int64
	BuildingRelations    int64
	AreaRelations        int64
	TranslationRelations int64
}

// Work is the per-tile workload the planner compares with
// TileOptions.MaxElements: the streams whose size is proportional to a tile's
// area. Address nodes, road and building ways, building relations and area
// relations are counted. Zone relations and translation relations are
// excluded: zones are few, large, and mostly independent of a tile's area,
// and translations are one global stream, so counting them in every tile would
// only make the split depend on data a tile cannot shed.
func (c Counts) Work() int64 {
	return c.AddressNodes + c.RoadWays + c.BuildingWays +
		c.BuildingRelations + c.AreaRelations
}

// IsAddressBuilding reports whether tags describe an addressable building:
// a building with a house number and a street.
func IsAddressBuilding(tags osm.Tags) bool {
	return tags.HasTag("building") &&
		tags.HasTag("addr:housenumber") &&
		tags.HasTag("addr:street")
}

// IsRoadHighway reports whether tags put the way on the cached road network.
func IsRoadHighway(tags osm.Tags) bool {
	switch tags.Find("highway") {
	case "motorway", "trunk", "primary", "secondary", "tertiary", "residential", "unclassified":
		return true
	}
	return false
}

// ClassifyWay returns the way's role. Addressable buildings are classified
// first, matching the generator's original precedence; ok is false for ways the
// generator ignores.
func ClassifyWay(tags osm.Tags) (kind WayKind, ok bool) {
	if IsAddressBuilding(tags) {
		return WayBuilding, true
	}
	if IsRoadHighway(tags) {
		return WayRoad, true
	}
	return 0, false
}

// ClassifyRelation returns every geometry role a relation plays. Only boundary
// and multipolygon relations can be zones, buildings or areas. All applicable
// bits are set, so the generator can apply its own precedence (area, then
// building). Zone relations are streamed separately by IterZones; the
// RelationZone bit stays for source classification and tests. Name translations
// are not a geometry role and come from IterTranslations instead, so
// associatedStreet and route relations classify as nothing here.
func ClassifyRelation(tags osm.Tags) RelationKinds {
	var kinds RelationKinds

	switch tags.Find("type") {
	case "boundary", "multipolygon":
		switch tags.Find("landuse") {
		case "quarry", "industrial":
			kinds |= RelationKinds(RelationArea)
		}
		if tags.Find("boundary") == "protected_area" {
			kinds |= RelationKinds(RelationArea)
		}
		if IsAddressBuilding(tags) {
			kinds |= RelationKinds(RelationBuilding)
		}
		if _, ok := ClassifyZone(tags); ok {
			kinds |= RelationKinds(RelationZone)
		}
	}

	return kinds
}

// NodeCoord is the location of a node resolved by NodeCoords. Found is false
// when the node is not in the repository.
type NodeCoord struct {
	Lon, Lat float64
	Found    bool
}

// CoordCacheStats are the counters of a node coordinate cache.
type CoordCacheStats struct {
	Hits          uint64 // served from the main queue
	ProbationHits uint64 // served from probation (and promoted)
	Misses        uint64 // block had to be decoded
	GhostAdmits   uint64 // new blocks admitted straight to main by the ghost filter
	Evictions     uint64 // blocks dropped from main
	Entries       int
	Bytes         int64
}

// Metadata describes the data a repository serves.
type Metadata struct {
	DateCreated time.Time
	Source      string
	Version     string
}
