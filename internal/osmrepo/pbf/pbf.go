// Package pbf adapts the osmpbfdb reader to osmrepo.Source.
package pbf

import (
	"errors"
	"iter"
	"slices"
	"sync"

	"github.com/paulmach/osm"
	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Repository is an osmrepo.Source backed by an osmpbfdb database.
type Repository struct {
	db osmpbfdb.OsmDB
}

// New wraps db as an osmrepo.Source.
func New(db osmpbfdb.OsmDB) *Repository {
	return &Repository{db: db}
}

var (
	_ osmrepo.Source          = (*Repository)(nil)
	_ osmrepo.WaySource       = (*Repository)(nil)
	_ osmrepo.NodeSource      = (*Repository)(nil)
	_ osmrepo.NodeCoordSource = (*Repository)(nil)
	_ osmrepo.StatsSource     = (*Repository)(nil)
)

func (r *Repository) IterNodes() iter.Seq2[*osm.Node, error] {
	return r.db.IterNodes()
}

func (r *Repository) IterWays() iter.Seq2[*osm.Way, error] {
	return r.db.IterWays()
}

func (r *Repository) IterRelations() iter.Seq2[*osm.Relation, error] {
	return r.db.IterRelations()
}

func (r *Repository) CountNodes() int64 {
	return r.db.CountNodes()
}

func (r *Repository) CountWays() int64 {
	return r.db.CountWays()
}

func (r *Repository) CountRelations() int64 {
	return r.db.CountRelations()
}

func (r *Repository) Close() error {
	return r.db.Close()
}

func (r *Repository) GetWay(id osm.WayID) (*osm.Way, error) {
	return r.db.GetWay(id)
}

func (r *Repository) GetNode(id osm.NodeID) (*osm.Node, error) {
	return r.db.GetNode(id)
}

// coordScratchPool holds the osmpbfdb-typed destination buffers that
// GetNodeCoords converts into osmrepo.NodeCoord buffers. The arrays contain no
// pointers, so they can be reused without clearing.
var coordScratchPool = sync.Pool{
	New: func() any {
		s := make([]osmpbfdb.NodeCoord, 0, 16)
		return &s
	},
}

// GetNodeCoords implements osmrepo.NodeCoordSource. It uses the database's
// batch resolver when available and otherwise looks every node up with
// GetNode; a missing node is reported as Found == false, not as a batch error.
func (r *Repository) GetNodeCoords(ids []osm.NodeID, dst []osmrepo.NodeCoord) error {
	if resolver, ok := r.db.(osmpbfdb.NodeCoordResolver); ok {
		scratch := coordScratchPool.Get().(*[]osmpbfdb.NodeCoord)
		coords := slices.Grow((*scratch)[:0], len(ids))[:len(ids)]
		err := resolver.GetNodeCoords(ids, coords)
		for i, c := range coords {
			dst[i] = osmrepo.NodeCoord{Lon: c.Lon, Lat: c.Lat, Found: c.Found}
		}
		*scratch = coords
		coordScratchPool.Put(scratch)
		return err
	}

	var firstErr error
	for i, id := range ids {
		node, err := r.db.GetNode(id)
		switch {
		case err != nil:
			dst[i] = osmrepo.NodeCoord{}
			if !errors.Is(err, osmpbfdb.ErrNotFound) && firstErr == nil {
				firstErr = err
			}
		case node == nil:
			dst[i] = osmrepo.NodeCoord{}
		default:
			dst[i] = osmrepo.NodeCoord{Lon: node.Lon, Lat: node.Lat, Found: true}
		}
	}
	return firstErr
}

// CoordCacheStats implements osmrepo.StatsSource.
func (r *Repository) CoordCacheStats() osmrepo.CoordCacheStats {
	statser, ok := r.db.(osmpbfdb.CoordCacheStatser)
	if !ok {
		return osmrepo.CoordCacheStats{}
	}
	s := statser.CoordCacheStats()
	return osmrepo.CoordCacheStats{
		Hits:          s.Hits,
		ProbationHits: s.ProbationHits,
		Misses:        s.Misses,
		GhostAdmits:   s.GhostAdmits,
		Evictions:     s.Evictions,
		Entries:       s.Entries,
		Bytes:         s.Bytes,
	}
}
