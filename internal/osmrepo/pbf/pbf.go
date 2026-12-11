// Package pbf adapts the osmpbfdb reader to osmrepo.RawRepository and to the
// projected osmrepo.Repository, which it implements natively.
package pbf

import (
	"errors"
	"iter"
	"log/slog"
	"slices"
	"sync"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Repository is an osmrepo.RawRepository backed by an osmpbfdb database.
type Repository struct {
	db     osmpbfdb.OsmDB
	locale string
}

// Option configures a PBF repository.
type Option func(*Repository)

// WithLocale sets the OSM locale key used by IterTranslations, for example
// "ru", "be", "zh-Hans" or "sr-Latn". Empty disables the translation stream.
func WithLocale(locale string) Option {
	return func(r *Repository) { r.locale = locale }
}

// New wraps db as an osmrepo.RawRepository.
func New(db osmpbfdb.OsmDB, opts ...Option) *Repository {
	r := &Repository{db: db}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

var _ osmrepo.RawRepository = (*Repository)(nil)

// IterAddressNodes yields the address nodes of the database, in node id order.
func (r *Repository) IterAddressNodes() iter.Seq2[*osm.Node, error] {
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

// IterWays yields the ways the generator consumes, classified by kind, in way
// id order.
func (r *Repository) IterWays() iter.Seq2[osmrepo.Way, error] {
	return func(yield func(osmrepo.Way, error) bool) {
		for way, err := range r.db.IterWays() {
			if err != nil {
				yield(osmrepo.Way{}, err)
				return
			}
			if way == nil {
				continue
			}
			kind, ok := osmrepo.ClassifyWay(way.Tags)
			if !ok {
				continue
			}
			if !yield(osmrepo.Way{Object: way, Kind: kind}, nil) {
				return
			}
		}
	}
}

// IterRelations yields the geometry relations the generator consumes,
// classified by kind, in relation id order. Name-translation relations are not
// geometry and come from IterTranslations.
func (r *Repository) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	return func(yield func(osmrepo.Relation, error) bool) {
		for rel, err := range r.db.IterRelations() {
			if err != nil {
				yield(osmrepo.Relation{}, err)
				return
			}
			if rel == nil {
				continue
			}
			kinds := osmrepo.ClassifyRelation(rel.Tags)
			if kinds == 0 {
				continue
			}
			if !yield(osmrepo.Relation{Object: rel, Kinds: kinds}, nil) {
				return
			}
		}
	}
}

// IterTranslations yields the name translations carried by associatedStreet
// and route relations, in relation id order. An empty locale yields an empty
// stream without scanning the database.
func (r *Repository) IterTranslations() iter.Seq2[osmrepo.NameTranslation, error] {
	return func(yield func(osmrepo.NameTranslation, error) bool) {
		if r.locale == "" {
			return
		}
		for rel, err := range r.db.IterRelations() {
			if err != nil {
				yield(osmrepo.NameTranslation{}, err)
				return
			}
			if rel == nil {
				continue
			}
			switch rel.Tags.Find("type") {
			case "associatedStreet", "route":
			default:
				continue
			}
			translation, ok := osmrepo.LocalizedPair(rel.Tags, r.locale)
			if !ok {
				continue
			}
			if !yield(translation, nil) {
				return
			}
		}
	}
}

// IterZones yields the boundary and place zones of the database, in relation id
// order, with their polygons assembled from the member ways. A zone whose
// polygon cannot be assembled is logged and skipped.
func (r *Repository) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(yield func(osmrepo.Zone, error) bool) {
		for rel, err := range r.db.IterRelations() {
			if err != nil {
				yield(osmrepo.Zone{}, err)
				return
			}
			if rel == nil {
				continue
			}
			kind, ok := osmrepo.ClassifyZone(rel.Tags)
			if !ok {
				continue
			}
			poly, err := r.RelationPolygon(rel)
			if err != nil {
				slog.Default().Warn("skipping zone with unusable geometry",
					"id", rel.ID, "name", rel.Tags.Find("name"), "error", err)
				continue
			}
			if !yield(osmrepo.Zone{
				ID:      int64(rel.ID),
				Kind:    kind,
				Names:   osmrepo.LocalizedNamesFromTags(rel.Tags, "name", r.locale),
				Polygon: poly,
			}, nil) {
				return
			}
		}
	}
}

// wayGetterFunc adapts the private getWay method to osmrepo.WayGetter.
type wayGetterFunc func(id osm.WayID) (*osm.Way, error)

func (f wayGetterFunc) GetWay(id osm.WayID) (*osm.Way, error) { return f(id) }

// RelationPolygon assembles the geometry of a relation from its member ways.
func (r *Repository) RelationPolygon(rel *osm.Relation) (orb.MultiPolygon, error) {
	if rel == nil {
		return nil, osmrepo.ErrNotFound
	}
	return osmrepo.BuildPolygon(rel.Members, wayGetterFunc(r.getWay), r)
}

// getWay looks a member way up for relation geometry assembly.
func (r *Repository) getWay(id osm.WayID) (*osm.Way, error) {
	return r.db.GetWay(id)
}

// coordScratchPool holds the osmpbfdb-typed destination buffers that NodeCoords
// converts into osmrepo.NodeCoord buffers. The arrays contain no pointers, so
// they can be reused without clearing.
var coordScratchPool = sync.Pool{
	New: func() any {
		s := make([]osmpbfdb.NodeCoord, 0, 16)
		return &s
	},
}

// NodeCoords resolves node locations. It uses the database's batch resolver
// when available and otherwise looks every node up with GetNode; a missing node
// is reported as Found == false, not as a batch error.
func (r *Repository) NodeCoords(ids []osm.NodeID, dst []osmrepo.NodeCoord) error {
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
