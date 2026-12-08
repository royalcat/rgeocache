// Package osmrepo defines the source-agnostic OSM repository the generator
// reads. The PBF implementation lives in osmrepo/pbf; other sources (prepared
// exports, Postpass, ...) can implement the same interface.
//
// Source is deliberately a raw OSM stream: the generator's output depends on
// the parsed OSM objects, not on how a source produced them. Capabilities that
// not every source can provide are optional interfaces, and callers must fall
// back when the repository does not implement one.
package osmrepo

import (
	"errors"
	"iter"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

var (
	// ErrNotFound reports that an object is not present in the repository.
	ErrNotFound = errors.New("osm object not found")
	// ErrUnsupported reports that a repository cannot serve an optional
	// capability the caller needs.
	ErrUnsupported = errors.New("operation not supported by the repository")
)

// Source is the raw OSM stream consumed by the generator.
type Source interface {
	IterNodes() iter.Seq2[*osm.Node, error]
	IterWays() iter.Seq2[*osm.Way, error]
	IterRelations() iter.Seq2[*osm.Relation, error]

	CountNodes() int64
	CountWays() int64
	CountRelations() int64

	Close() error
}

// WaySource can look ways up by id. The generator needs it to assemble
// relation geometry from member ways.
type WaySource interface {
	GetWay(id osm.WayID) (*osm.Way, error)
}

// NodeSource can look nodes up by id. It is the fallback for sources without
// a batch coordinate lookup.
type NodeSource interface {
	GetNode(id osm.NodeID) (*osm.Node, error)
}

// NodeCoordSource can resolve many node locations in one call without
// decoding whole nodes.
type NodeCoordSource interface {
	GetNodeCoords(ids []osm.NodeID, dst []NodeCoord) error
}

// RelationPolygonSource can render the geometry of a relation itself. Sources
// that can do this avoid the member-way lookup entirely.
type RelationPolygonSource interface {
	RelationPolygon(rel *osm.Relation) (orb.MultiPolygon, bool)
}

// MetadataSource reports generation metadata of the source.
type MetadataSource interface {
	Metadata() Metadata
}

// StatsSource exposes the statistics of the node coordinate cache.
type StatsSource interface {
	CoordCacheStats() CoordCacheStats
}

// NodeCoord is the location of a node resolved by GetNodeCoords. Found is
// false when the node is not in the repository.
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
