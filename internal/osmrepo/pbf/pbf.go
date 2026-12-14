// Package pbf provides the osmrepo.Repository domain streams backed by an
// osmpbfdb database. The database is indexed by object id, so every stream
// scans its object type in id order and applies the shared classification and
// projection rules (osmrepo.ClassifyWay, ClassifyRelation, ClassifyZone and the
// projection helpers) before yielding a domain record.
//
// Ways from a PBF file do not always carry their node coordinates, so the PBF
// repository also implements osmrepo.NodeResolver: the generator resolves the
// missing nodes in parallel batches through the database's coordinate cache.
package pbf

import (
	"errors"
	"iter"
	"slices"
	"sync"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Repository is an osmrepo.Repository backed by an osmpbfdb database.
type Repository struct {
	db     osmpbfdb.OsmDB
	locale string

	// relationOnce builds the classified relation index: one database scan
	// serves IterTranslations, IterZones and IterRelationFeatures, and records
	// the member way ids relation geometry needs.
	relationOnce sync.Once
	relationErr  error
	zones        []indexedZone
	features     []classifiedRelation
	translations []osmrepo.NameTranslation
	memberWays   map[osm.WayID]struct{}

	// wayCache keeps the relation member ways already seen by IterWayFeatures,
	// so relation polygon assembly does not have to decode their blocks again.
	wayMu    sync.Mutex
	wayCache map[osm.WayID]*osm.Way

	// polyCache shares an assembled polygon between the zone pass and the
	// relation-feature pass for relations that play both roles.
	polyMu    sync.Mutex
	polyCache map[osm.RelationID]orb.MultiPolygon
}

// Option configures a PBF repository.
type Option func(*Repository)

// WithLocale sets the OSM locale key used by IterTranslations and the domain
// projections, for example "ru", "be", "zh-Hans" or "sr-Latn". Empty disables
// the translation stream and projects only official names.
func WithLocale(locale string) Option {
	return func(r *Repository) { r.locale = locale }
}

// New wraps db as an osmrepo.Repository.
func New(db osmpbfdb.OsmDB, opts ...Option) *Repository {
	r := &Repository{db: db}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// classifiedWay is one way with the role the shared classifier assigned.
type classifiedWay struct {
	Object *osm.Way
	Kind   osmrepo.WayKind
}

// classifiedRelation is one relation with every geometry role it plays.
type classifiedRelation struct {
	Object *osm.Relation
	Kinds  osmrepo.RelationKinds
}

// iterAddressNodes yields the raw address nodes of the database, in node id
// order.
func (r *Repository) iterAddressNodes() iter.Seq2[*osm.Node, error] {
	return func(yield func(*osm.Node, error) bool) {
		for node, err := range r.db.IterNodes() {
			if err != nil {
				yield(nil, err)
				return
			}
			if node == nil || !osmrepo.IsAddressBuilding(node.Tags) {
				continue
			}
			if !yield(node, nil) {
				return
			}
		}
	}
}

// iterWays yields the ways the generator consumes, classified by kind, in way
// id order.
func (r *Repository) iterWays() iter.Seq2[classifiedWay, error] {
	return func(yield func(classifiedWay, error) bool) {
		for way, err := range r.db.IterWays() {
			if err != nil {
				yield(classifiedWay{}, err)
				return
			}
			if way == nil {
				continue
			}
			// Cache every relation member way, including boundary/outline
			// ways that do not classify into a generated feature.
			r.cacheMemberWay(way)
			kind, ok := osmrepo.ClassifyWay(way.Tags)
			if !ok {
				continue
			}
			if !yield(classifiedWay{Object: way, Kind: kind}, nil) {
				return
			}
		}
	}
}

// iterRelations yields the geometry relations the generator consumes,
// classified by kind, in relation id order. Name-translation relations are not
// geometry and come from the translation stream.
func (r *Repository) iterRelations() iter.Seq2[classifiedRelation, error] {
	return func(yield func(classifiedRelation, error) bool) {
		for rel, err := range r.db.IterRelations() {
			if err != nil {
				yield(classifiedRelation{}, err)
				return
			}
			if rel == nil {
				continue
			}
			kinds := osmrepo.ClassifyRelation(rel.Tags)
			if kinds == 0 {
				continue
			}
			if !yield(classifiedRelation{Object: rel, Kinds: kinds}, nil) {
				return
			}
		}
	}
}

// coordScratchPool holds the osmpbfdb-typed destination buffers that NodeCoords
// converts into osmrepo.RoadNode buffers. The arrays contain no pointers, so
// they can be reused without clearing.
var coordScratchPool = sync.Pool{
	New: func() any {
		s := make([]osmpbfdb.NodeCoord, 0, 16)
		return &s
	},
}

// NodeCoords implements osmrepo.NodeResolver. It resolves node locations for
// the way nodes a PBF way leaves unresolved. It uses the database's batch
// resolver when available and otherwise looks every node up with GetNode; a
// missing node is reported as Found == false, not as a batch error.
func (r *Repository) NodeCoords(ids []osm.NodeID, dst []osmrepo.RoadNode) error {
	if resolver, ok := r.db.(osmpbfdb.NodeCoordResolver); ok {
		scratch := coordScratchPool.Get().(*[]osmpbfdb.NodeCoord)
		coords := slices.Grow((*scratch)[:0], len(ids))[:len(ids)]
		err := resolver.GetNodeCoords(ids, coords)
		for i, c := range coords {
			dst[i] = osmrepo.RoadNode{ID: ids[i], Lon: c.Lon, Lat: c.Lat, Found: c.Found}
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
			dst[i] = osmrepo.RoadNode{ID: id}
			if !errors.Is(err, osmpbfdb.ErrNotFound) && firstErr == nil {
				firstErr = err
			}
		case node == nil:
			dst[i] = osmrepo.RoadNode{ID: id}
		default:
			dst[i] = osmrepo.RoadNode{ID: id, Lon: node.Lon, Lat: node.Lat, Found: true}
		}
	}
	return firstErr
}

// Counts reports the database's object counts as overestimates: the database
// does not know which objects classify as relevant without a scan, and the
// counts only drive progress output. Every classified stream therefore gets the
// count of the object type it is drawn from, without any extra scan: the node
// count covers address nodes, the way count covers both roads and buildings,
// and the relation count covers every relation kind.
func (r *Repository) Counts() osmrepo.Counts {
	nodes := r.db.CountNodes()
	ways := r.db.CountWays()
	relations := r.db.CountRelations()
	return osmrepo.Counts{
		AddressNodes:         nodes,
		RoadWays:             ways,
		BuildingWays:         ways,
		ZoneRelations:        relations,
		BuildingRelations:    relations,
		AreaRelations:        relations,
		TranslationRelations: relations,
	}
}

// worldBBox is the area a PBF plan reports. A PBF repository has no configured
// bbox: the input files are already the spatial extract the caller chose.
var worldBBox = orb.Bound{Min: orb.Point{-180, -90}, Max: orb.Point{180, 90}}

// PlanTiles implements osmrepo.TilePlanner. PBF planning is not spatial: the
// database indexes objects by id, not by geometry, so it cannot count an
// arbitrary bbox without a full scan. The repository therefore reports one
// tile covering the world with the database's object counts (which are
// overestimates of the classified streams, see Counts). Sharding a PBF input
// by file (several --input files, or splitting the extract beforehand) stays
// external.
func (r *Repository) PlanTiles(opts osmrepo.TileOptions) ([]osmrepo.Tile, error) {
	if _, err := opts.Normalize(); err != nil {
		return nil, err
	}
	return []osmrepo.Tile{{BBox: worldBBox, Counts: r.Counts()}}, nil
}

// Metadata returns an empty metadata block: a PBF file carries no generation
// timestamp.
func (r *Repository) Metadata() osmrepo.Metadata {
	return osmrepo.Metadata{}
}

// Stats reports the node coordinate cache statistics of the database.
func (r *Repository) Stats() osmrepo.CoordCacheStats {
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

// Close closes the underlying database.
func (r *Repository) Close() error {
	return r.db.Close()
}
