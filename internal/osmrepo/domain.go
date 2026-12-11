package osmrepo

import (
	cachemodel "github.com/royalcat/rgeocache/cachesaver/model"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// LocalizedNames is one OSM name in its official and locale-localized forms.
// Localized is empty when the source has no name:<locale> tag for the object.
type LocalizedNames struct {
	Official  string
	Localized string
}

// LocalizedNamesFromTags reads the key tag as the official name and key:<locale>
// as the localized one. It does not consult the name-translation cache; the
// generator applies translations after the stream is read.
func LocalizedNamesFromTags(tags osm.Tags, key, locale string) LocalizedNames {
	names := LocalizedNames{Official: tags.Find(key)}
	if locale != "" {
		names.Localized = tags.Find(key + ":" + locale)
	}
	return names
}

// AddressPoint is one addressable address node.
type AddressPoint struct {
	Lon, Lat    float64
	Name        LocalizedNames
	Street      LocalizedNames
	HouseNumber string
	City        LocalizedNames
}

// RoadNode is one node of a way-backed feature. Found reports whether Lon and
// Lat are already resolved; a source that does not carry way coordinates leaves
// it false and the generator resolves the node through NodeResolver.
type RoadNode struct {
	ID       osm.NodeID
	Lon, Lat float64
	Found    bool
}

// Road is one cached road way.
type Road struct {
	ID     int64
	Nodes  []RoadNode
	Ref    string
	Name   LocalizedNames
	Street LocalizedNames
	City   LocalizedNames
	Class  uint8
	Oneway uint8
}

// Building is one addressable building, either a way (WayNodes) or a relation
// (Polygon). WayNodes carries the ring node ids and, where the source already
// has them, their coordinates; the generator resolves the missing ones.
type Building struct {
	ID          int64
	WayNodes    []RoadNode
	Polygon     orb.MultiPolygon
	Name        LocalizedNames
	Street      LocalizedNames
	HouseNumber string
	City        LocalizedNames
}

// AreaKind is the fill density of a sparse area.
type AreaKind uint8

const (
	// AreaIndustrial is an industrial or quarry area; it is filled denser.
	AreaIndustrial AreaKind = iota
	// AreaProtected is a protected area; it is filled sparser.
	AreaProtected
)

// Area is one industrial/quarry or protected area filled with sparse points.
type Area struct {
	ID      int64
	Kind    AreaKind
	Polygon orb.MultiPolygon
	Name    LocalizedNames
	City    LocalizedNames
}

// WayFeature is one classified way yielded by IterWayFeatures. Exactly one of
// Road and Building is set.
type WayFeature struct {
	ID       int64
	Road     *Road
	Building *Building
}

// RelationFeature is one geometry relation yielded by IterRelationFeatures. A
// relation can be both an area and a building; the generator applies its own
// precedence (area first). Both pointers are nil for a relation that only
// classifies as a zone, so the generator still sees and counts it.
type RelationFeature struct {
	ID       int64
	Building *Building
	Area     *Area
}

// highwayClasses maps the OSM highway values kept in the cache to the class
// byte stored on graph edges.
var highwayClasses = map[string]uint8{
	"motorway":     cachemodel.GraphClassMotorway,
	"trunk":        cachemodel.GraphClassTrunk,
	"primary":      cachemodel.GraphClassPrimary,
	"secondary":    cachemodel.GraphClassSecondary,
	"tertiary":     cachemodel.GraphClassTertiary,
	"residential":  cachemodel.GraphClassResidential,
	"unclassified": cachemodel.GraphClassUnclassified,
}

// HighwayClass returns the graph class of a way's highway tag. ok is false for
// a highway value the cache does not keep.
func HighwayClass(tags osm.Tags) (class uint8, ok bool) {
	class, ok = highwayClasses[tags.Find("highway")]
	return class, ok
}

// OnewayDirection maps OSM oneway tagging to the graph direction enum.
// Roundabouts are one-way by convention unless tagged otherwise.
func OnewayDirection(tags osm.Tags) uint8 {
	switch tags.Find("oneway") {
	case "yes", "true", "1":
		return cachemodel.GraphOnewayForward
	case "-1", "reverse":
		return cachemodel.GraphOnewayBackward
	case "no", "false", "0", "reversible":
		return cachemodel.GraphOnewayBoth
	}

	if tags.Find("junction") == "roundabout" {
		return cachemodel.GraphOnewayForward
	}
	return cachemodel.GraphOnewayBoth
}

// AreaKindFromTags classifies a fillable area relation. Industrial and quarry
// areas are filled denser than protected areas.
func AreaKindFromTags(tags osm.Tags) AreaKind {
	switch tags.Find("landuse") {
	case "quarry", "industrial":
		return AreaIndustrial
	}
	return AreaProtected
}
