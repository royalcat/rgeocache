package postpass

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"sort"
	"strconv"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/wkb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// localePattern is the shape of a safe OSM locale key. Config.Locale is
// embedded in a tag key in the localization query, so anything that could
// escape the key is rejected in New.
var localePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// relationGeometrySQL selects one page of geometry relations inside the
// configured bbox, ordered and keyset-paginated by osm_id.
//
// postpass_polygon only holds relations flex processed as polygons, so the
// table itself already restricts rows to boundary and multipolygon relations.
// It cannot be filtered on p.tags->>'type': Postpass reads the relation type
// into a flex variable, which removes it from the tags stored on the row.
//
// The category filters mirror the building and area relation kinds the
// generator consumes: industrial/quarry areas, protected areas and addressable
// building relations. Zones are read by IterZones with a query of their own, so
// a zone-only relation is not returned here; a relation that is also a building
// or area still is. The generator applies its own finer filters, so a row is
// only a candidate here.
//
// The bbox is exact, not a scan hint: a bounding-box overlap alone would let a
// relation whose polygon spans the antimeridian (Alaskan protected areas, for
// instance) pass even though its geometry is on the other side of the planet.
// ST_Intersects is the exact filter; the && operator stays first so the GiST
// index bounds the rows before the exact test runs.
//
// Only the fillable area relations are clipped to the envelope. Their polygon
// drives the generator's Poisson area fill, which samples the polygon's
// bounding box and keeps the points inside it, so an unclipped area that
// merely touches the bbox would scatter points across the whole world.
// Building relations keep their full geometry because the generator only uses
// their centroid. The CASE returns the same column the query would have
// returned without clipping; it is still WKB/base64 encoded.
func (r *Repository) relationGeometrySQL(last int64) string {
	env := envelopeExpr(r.bbox)
	return "SELECT p.osm_id AS id,\n" +
		"       p.tags AS tags,\n" +
		"       encode(ST_AsBinary(\n" +
		"         CASE WHEN p.tags->>'landuse' IN ('quarry','industrial')\n" +
		"                   OR p.tags->>'boundary' = 'protected_area'\n" +
		"              THEN ST_CollectionExtract(ST_Intersection(p.geom, " + env + "), 3)\n" +
		"              ELSE p.geom\n" +
		"         END), 'base64') AS geom\n" +
		"FROM postpass_polygon p\n" +
		"WHERE p.osm_type = 'R'\n" +
		"  AND p.geom && " + env + "\n" +
		"  AND ST_Intersects(p.geom, " + env + ")\n" +
		"  AND (\n" +
		"        p.tags->>'landuse' IN ('quarry','industrial')\n" +
		"     OR p.tags->>'boundary' = 'protected_area'\n" +
		"     OR (p.tags ? 'building' AND p.tags ? 'addr:housenumber' AND p.tags ? 'addr:street')\n" +
		"  )\n" +
		"  AND p.osm_id > " + strconv.FormatInt(last, 10) + "\n" +
		"ORDER BY p.osm_id\n" +
		"LIMIT " + strconv.Itoa(r.pageSize)
}

// zoneGeometrySQL selects one page of admin and place zone relations inside the
// configured bbox, ordered and keyset-paginated by osm_id.
//
// Zone polygons are never clipped: the border trees need the whole polygon, so
// a zone that contains the bbox without a member way inside it still classifies
// every point correctly. The bbox stays exact for the same reason as the
// geometry query: && bounds the GiST scan, ST_Intersects drops a mere bbox
// overlap on the other side of the planet. County and region levels plus the
// settlement place values mirror osmrepo.ClassifyZone; the classifier still
// decides after the row is decoded.
func (r *Repository) zoneGeometrySQL(last int64) string {
	env := envelopeExpr(r.bbox)
	return "SELECT p.osm_id AS id,\n" +
		"       p.tags AS tags,\n" +
		"       encode(ST_AsBinary(p.geom), 'base64') AS geom\n" +
		"FROM postpass_polygon p\n" +
		"WHERE p.osm_type = 'R'\n" +
		"  AND p.geom && " + env + "\n" +
		"  AND ST_Intersects(p.geom, " + env + ")\n" +
		"  AND (\n" +
		"        p.tags->>'admin_level' IN ('2','4')\n" +
		"     OR p.tags->>'place' IN ('city','town','village','hamlet','isolated_dwelling','farm')\n" +
		"  )\n" +
		"  AND p.osm_id > " + strconv.FormatInt(last, 10) + "\n" +
		"ORDER BY p.osm_id\n" +
		"LIMIT " + strconv.Itoa(r.pageSize)
}

// relationLocalizationSQL selects one page of name-translation relations,
// ordered and keyset-paginated by id. The locale is validated in New, so it is
// safe to embed in the name:<locale> tag key.
//
// planet_osm_rels has no spatial column, so this query cannot use the bbox and
// scans the middle table in id order. Pagination bounds the memory and answer
// size of one request, not the scan: the server still walks the table up to
// the last matching id. The stream is only issued when Config.Locale is set.
func (r *Repository) relationLocalizationSQL(last int64) string {
	return "SELECT id, tags\n" +
		"FROM planet_osm_rels\n" +
		"WHERE tags->>'type' IN ('associatedStreet','route')\n" +
		"  AND tags ? 'name'\n" +
		"  AND tags ? 'name:" + r.locale + "'\n" +
		"  AND id > " + strconv.FormatInt(last, 10) + "\n" +
		"ORDER BY id\n" +
		"LIMIT " + strconv.Itoa(r.pageSize)
}

// resetRelationPolygons drops the polygons recorded by a previous call. It is
// called at the start of IterRelations, before any worker can consume the new
// call's polygons.
func (r *Repository) resetRelationPolygons() {
	r.polysMu.Lock()
	r.polys = make(map[int64]orb.MultiPolygon)
	r.polysMu.Unlock()
}

// RelationPolygon implements osmrepo.Repository. It returns the geometry
// stored for a relation by IterRelations, so the generator does not have to
// assemble the polygon from member ways. Localization relations and unknown
// ids report osmrepo.ErrNotFound.
func (r *Repository) RelationPolygon(rel *osm.Relation) (orb.MultiPolygon, error) {
	if rel == nil {
		return nil, osmrepo.ErrNotFound
	}
	r.polysMu.RLock()
	poly, ok := r.polys[int64(rel.ID)]
	r.polysMu.RUnlock()
	if !ok {
		return nil, osmrepo.ErrNotFound
	}
	return poly, nil
}

// IterRelations yields the classified building, area and translation relations,
// ordered by relation id. Two keyset-paginated id-ordered streams are merged:
// geometry relations from postpass_polygon and, when Config.Locale is set,
// name-translation relations from planet_osm_rels. An id present in both is
// yielded once, from the geometry stream. Zones have their own stream in
// IterZones and are not returned here unless the same relation also classifies
// as a building or an area.
//
// The geometry of every geometry relation is recorded before the relation is
// yielded, so RelationPolygon can serve the workers that consume it. The map is
// reset when IterRelations is called; it is deliberately not cleared when the
// iterator ends, because workers may still resolve relations after the last
// yield. The generator calls IterRelations twice, but waits for its workers
// before the second call, so the reset cannot race with them.
//
// A single relation with malformed tags or unusable geometry is logged and
// skipped, matching the generator's per-object error handling. HTTP errors and
// rows that cannot be decoded at all end the iteration and are yielded as the
// second value.
func (r *Repository) IterRelations() iter.Seq2[osmrepo.Relation, error] {
	r.resetRelationPolygons()

	return func(yield func(osmrepo.Relation, error) bool) {
		for rel, err := range r.iterMergedRelations() {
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

// IterZones yields the admin and place zones that intersect the configured
// bbox, ordered by relation id, with their polygons. A row with malformed tags
// or unusable geometry is logged and skipped, matching the other streams; a row
// that cannot be decoded at all ends the iteration and is yielded as the second
// value.
func (r *Repository) IterZones() iter.Seq2[osmrepo.Zone, error] {
	return func(yield func(osmrepo.Zone, error) bool) {
		var last int64

		for {
			rows, err := r.query(context.Background(), r.zoneGeometrySQL(last))
			if err != nil {
				yield(osmrepo.Zone{}, err)
				return
			}
			if len(rows) == 0 {
				return
			}

			for _, raw := range rows {
				zone, id, err := r.decodeZoneGeometry(raw)
				if err != nil {
					yield(osmrepo.Zone{}, err)
					return
				}
				if id <= last {
					yield(osmrepo.Zone{}, fmt.Errorf("postpass: zone ids did not advance: got %d after %d", id, last))
					return
				}
				last = id
				if zone == nil {
					continue
				}
				if !yield(*zone, nil) {
					return
				}
			}

			if len(rows) < r.pageSize {
				return
			}
		}
	}
}

// iterMergedRelations yields the decodable geometry and localization relations
// in id order.
func (r *Repository) iterMergedRelations() iter.Seq2[*osm.Relation, error] {
	return func(yield func(*osm.Relation, error) bool) {
		ctx := context.Background()
		geoNext, geoStop := iter.Pull2(r.iterRelationGeometries(ctx))
		defer geoStop()

		// The localization stream is only needed when a locale is configured.
		var (
			locNext func() (*osm.Relation, error, bool)
			locStop func()
		)
		if r.locale != "" {
			locNext, locStop = iter.Pull2(r.iterRelationLocalizations(ctx))
			defer locStop()
		}

		geoRel, geoOK, geoErr := pullRelation(geoNext)
		var (
			locRel *osm.Relation
			locOK  bool
			locErr error
		)
		if locNext != nil && geoErr == nil {
			locRel, locOK, locErr = pullRelation(locNext)
		}

		for {
			if geoErr != nil {
				yield(nil, geoErr)
				return
			}
			if locErr != nil {
				yield(nil, locErr)
				return
			}

			switch {
			case geoOK && (!locOK || geoRel.ID < locRel.ID):
				if !yield(geoRel, nil) {
					return
				}
				geoRel, geoOK, geoErr = pullRelation(geoNext)
			case locOK && (!geoOK || locRel.ID < geoRel.ID):
				if !yield(locRel, nil) {
					return
				}
				locRel, locOK, locErr = pullRelation(locNext)
			case geoOK && locOK:
				// The same relation in both streams: the geometry variant is
				// the useful one, so yield it once and advance both.
				if !yield(geoRel, nil) {
					return
				}
				geoRel, geoOK, geoErr = pullRelation(geoNext)
				locRel, locOK, locErr = pullRelation(locNext)
			default:
				return
			}
		}
	}
}

// pullRelation advances one relation stream; ok is false when it is over.
func pullRelation(next func() (*osm.Relation, error, bool)) (*osm.Relation, bool, error) {
	rel, err, ok := next()
	if !ok {
		return nil, false, nil
	}
	return rel, true, err
}

// iterRelationGeometries yields the decodable geometry relations in id order.
// A row with malformed tags or unusable geometry is logged and skipped; every
// row id still advances the keyset so pagination cannot loop.
func (r *Repository) iterRelationGeometries(ctx context.Context) iter.Seq2[*osm.Relation, error] {
	return func(yield func(*osm.Relation, error) bool) {
		var last int64

		for {
			rows, err := r.query(ctx, r.relationGeometrySQL(last))
			if err != nil {
				yield(nil, err)
				return
			}
			if len(rows) == 0 {
				return
			}

			for _, raw := range rows {
				rel, id, err := r.decodeRelationGeometry(raw)
				if err != nil {
					yield(nil, err)
					return
				}
				if id <= last {
					yield(nil, fmt.Errorf("postpass: relation ids did not advance: got %d after %d", id, last))
					return
				}
				last = id
				if rel == nil {
					continue
				}
				if !yield(rel, nil) {
					return
				}
			}

			if len(rows) < r.pageSize {
				return
			}
		}
	}
}

// iterRelationLocalizations yields the decodable name-translation relations in
// id order. Its rows carry no geometry; malformed tags are logged and skipped.
func (r *Repository) iterRelationLocalizations(ctx context.Context) iter.Seq2[*osm.Relation, error] {
	return func(yield func(*osm.Relation, error) bool) {
		var last int64

		for {
			rows, err := r.query(ctx, r.relationLocalizationSQL(last))
			if err != nil {
				yield(nil, err)
				return
			}
			if len(rows) == 0 {
				return
			}

			for _, raw := range rows {
				rel, id, err := r.decodeRelationLocalization(raw)
				if err != nil {
					yield(nil, err)
					return
				}
				if id <= last {
					yield(nil, fmt.Errorf("postpass: relation ids did not advance: got %d after %d", id, last))
					return
				}
				last = id
				if rel == nil {
					continue
				}
				if !yield(rel, nil) {
					return
				}
			}

			if len(rows) < r.pageSize {
				return
			}
		}
	}
}

// relationRow is one row of the relation queries, with options[geojson]=false.
// Geom is absent from the localization rows and may be null or empty on a
// geometry row.
type relationRow struct {
	ID   int64           `json:"id"`
	Tags json.RawMessage `json:"tags"`
	Geom *string         `json:"geom"`
}

// decodeRelationGeometry decodes one geometry relation and records its polygon.
// It returns the row's id even when the relation is skipped (nil relation,
// already logged) so the caller can keep paginating. Only a row that cannot be
// decoded at all is an error.
func (r *Repository) decodeRelationGeometry(raw json.RawMessage) (*osm.Relation, int64, error) {
	var row relationRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, 0, fmt.Errorf("postpass: decode relation row: %w", err)
	}

	tags, err := decodeTags(row.Tags)
	if err != nil {
		r.logger.Warn("postpass: skipping relation with malformed tags", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}
	if row.Geom == nil || *row.Geom == "" {
		r.logger.Warn("postpass: skipping relation without geometry", "id", row.ID)
		return nil, row.ID, nil
	}

	poly, err := decodeRelationPolygon(*row.Geom)
	if err != nil {
		r.logger.Warn("postpass: skipping relation with unusable geometry", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}

	tags = restoreRelationType(tags)

	r.polysMu.Lock()
	r.polys[row.ID] = poly
	r.polysMu.Unlock()

	return &osm.Relation{
		ID:      osm.RelationID(row.ID),
		Tags:    tags,
		Visible: true,
	}, row.ID, nil
}

// decodeZoneGeometry decodes one zone relation row. It returns the row's id even
// when the zone is skipped (nil zone, already logged) so the caller can keep
// paginating. Only a row that cannot be decoded at all is an error.
func (r *Repository) decodeZoneGeometry(raw json.RawMessage) (*osmrepo.Zone, int64, error) {
	var row relationRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, 0, fmt.Errorf("postpass: decode relation row: %w", err)
	}

	tags, err := decodeTags(row.Tags)
	if err != nil {
		r.logger.Warn("postpass: skipping zone with malformed tags", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}
	if row.Geom == nil || *row.Geom == "" {
		r.logger.Warn("postpass: skipping zone without geometry", "id", row.ID)
		return nil, row.ID, nil
	}

	poly, err := decodeRelationPolygon(*row.Geom)
	if err != nil {
		r.logger.Warn("postpass: skipping zone with unusable geometry", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}

	// postpass_polygon never stores the relation type; restore it before the
	// shared classifier runs, exactly as the geometry stream does.
	tags = restoreRelationType(tags)

	kind, ok := osmrepo.ClassifyZone(tags)
	if !ok {
		return nil, row.ID, nil
	}

	return &osmrepo.Zone{
		ID:      row.ID,
		Kind:    kind,
		Tags:    tags,
		Polygon: poly,
	}, row.ID, nil
}

// restoreRelationType restores the type tag Postpass reads into a flex variable
// and therefore does not store in postpass_polygon tags. A row whose tags do
// carry a type (a future Postpass change) keeps it. The geometry and zone
// decoders and the generator all treat multipolygon and boundary alike, but
// osmrepo.ClassifyZone and the building filter require some type tag.
func restoreRelationType(tags osm.Tags) osm.Tags {
	if tags.Find("type") != "" {
		return tags
	}
	tags = append(tags, osm.Tag{Key: "type", Value: "multipolygon"})
	sort.Slice(tags, func(i, j int) bool { return tags[i].Key < tags[j].Key })
	return tags
}

// decodeRelationLocalization decodes one localization relation row. It carries
// no geometry, so nothing is recorded for RelationPolygon.
func (r *Repository) decodeRelationLocalization(raw json.RawMessage) (*osm.Relation, int64, error) {
	var row relationRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, 0, fmt.Errorf("postpass: decode relation row: %w", err)
	}

	tags, err := decodeTags(row.Tags)
	if err != nil {
		r.logger.Warn("postpass: skipping relation with malformed tags", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}

	return &osm.Relation{
		ID:      osm.RelationID(row.ID),
		Tags:    tags,
		Visible: true,
	}, row.ID, nil
}

// decodeRelationPolygon decodes a base64 WKB relation geometry into the
// MultiPolygon the generator consumes.
func decodeRelationPolygon(encoded string) (orb.MultiPolygon, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode base64: %w", err)
	}
	geom, err := wkb.Unmarshal(data)
	if err != nil {
		return nil, fmt.Errorf("decode wkb: %w", err)
	}
	return relationMultiPolygon(geom)
}

// relationMultiPolygon normalizes a relation geometry to an orb.MultiPolygon.
// PostGIS stores a relation boundary either as a Polygon or a MultiPolygon;
// anything else (or an empty polygon set) is unusable.
func relationMultiPolygon(geom orb.Geometry) (orb.MultiPolygon, error) {
	switch g := geom.(type) {
	case orb.MultiPolygon:
		if !hasPolygonRing(g) {
			return nil, errors.New("empty multi-polygon geometry")
		}
		return g, nil
	case orb.Polygon:
		if !hasRing(g) {
			return nil, errors.New("empty polygon geometry")
		}
		return orb.MultiPolygon{g}, nil
	default:
		return nil, fmt.Errorf("relation geometry is %T, want Polygon or MultiPolygon", geom)
	}
}

// hasPolygonRing reports whether mp has at least one non-empty ring.
func hasPolygonRing(mp orb.MultiPolygon) bool {
	for _, poly := range mp {
		if hasRing(poly) {
			return true
		}
	}
	return false
}

// hasRing reports whether p has at least one non-empty ring.
func hasRing(p orb.Polygon) bool {
	for _, ring := range p {
		if len(ring) > 0 {
			return true
		}
	}
	return false
}
