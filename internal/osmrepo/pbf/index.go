package pbf

import (
	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// indexedZone is one zone relation kept by the relation index. The polygon is
// assembled only when the zone stream is read, because most relations are
// neither zones nor features.
type indexedZone struct {
	relation *osm.Relation
	kind     osmrepo.ZoneKind
}

// ensureRelationIndex scans the relation stream once and classifies it into the
// three relation consumers:
//
//   - zones for IterZones,
//   - geometry features for IterRelationFeatures,
//   - name translations for IterTranslations.
//
// It also records every member way of a zone or feature relation, which lets
// IterWayFeatures cache those ways while it is already reading the way stream.
// The index is immutable after the scan and is replayed by each consumer, so a
// generation scans relations once instead of once per stream.
func (r *Repository) ensureRelationIndex() error {
	r.relationOnce.Do(func() {
		r.memberWays = make(map[osm.WayID]struct{})

		for rel, err := range r.db.IterRelations() {
			if err != nil {
				r.relationErr = err
				return
			}
			if rel == nil {
				continue
			}

			if kind, ok := osmrepo.ClassifyZone(rel.Tags); ok {
				r.zones = append(r.zones, indexedZone{relation: rel, kind: kind})
			}

			kinds := osmrepo.ClassifyRelation(rel.Tags)
			if kinds != 0 {
				r.features = append(r.features, classifiedRelation{Object: rel, Kinds: kinds})
				for _, member := range rel.Members {
					if member.Type == osm.TypeWay && (member.Role == "outer" || member.Role == "inner") {
						r.memberWays[osm.WayID(member.Ref)] = struct{}{}
					}
				}
			}

			if r.locale == "" {
				continue
			}
			switch rel.Tags.Find("type") {
			case "associatedStreet", "route":
			default:
				continue
			}
			if translation, ok := osmrepo.LocalizedPair(rel.Tags, r.locale); ok {
				r.translations = append(r.translations, translation)
			}
		}
	})
	return r.relationErr
}

// cacheMemberWay stores a way that a zone or feature relation needs. It is
// called for every way the database yields, before classification, so outline
// ways that are not addressable buildings are cached too.
func (r *Repository) cacheMemberWay(way *osm.Way) {
	if way == nil {
		return
	}
	if _, ok := r.memberWays[way.ID]; !ok {
		return
	}

	r.wayMu.Lock()
	if r.wayCache == nil {
		r.wayCache = make(map[osm.WayID]*osm.Way)
	}
	r.wayCache[way.ID] = way
	r.wayMu.Unlock()
}

// getWay returns a cached relation member way when IterWayFeatures has already
// seen it, otherwise it falls back to the database lookup.
func (r *Repository) getWay(id osm.WayID) (*osm.Way, error) {
	r.wayMu.Lock()
	way, ok := r.wayCache[id]
	r.wayMu.Unlock()
	if ok {
		return way, nil
	}
	return r.db.GetWay(id)
}

// wayGetterFunc adapts getWay to osmrepo.WayGetter.
type wayGetterFunc func(id osm.WayID) (*osm.Way, error)

func (f wayGetterFunc) GetWay(id osm.WayID) (*osm.Way, error) { return f(id) }

// relationPolygon assembles a relation's polygon once and caches it. A relation
// that is both a zone and a building/area is assembled by the zone pass and
// reused by the relation-feature pass.
func (r *Repository) relationPolygon(rel *osm.Relation) (orb.MultiPolygon, error) {
	if rel == nil {
		return nil, osmrepo.ErrNotFound
	}

	r.polyMu.Lock()
	if poly, ok := r.polyCache[rel.ID]; ok {
		r.polyMu.Unlock()
		return poly, nil
	}
	r.polyMu.Unlock()

	poly, err := osmrepo.BuildPolygon(rel.Members, wayGetterFunc(r.getWay), r)
	if err != nil {
		return nil, err
	}

	r.polyMu.Lock()
	if r.polyCache == nil {
		r.polyCache = make(map[osm.RelationID]orb.MultiPolygon)
	}
	if _, ok := r.polyCache[rel.ID]; !ok {
		r.polyCache[rel.ID] = poly
	}
	r.polyMu.Unlock()
	return poly, nil
}
