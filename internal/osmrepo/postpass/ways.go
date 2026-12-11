package postpass

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/wkb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// cachedHighwayClasses is the SQL list of highway values the cached road
// network keeps. It mirrors osmrepo.IsRoadHighway; the two must stay in sync.
const cachedHighwayClasses = "'motorway','trunk','primary','secondary','tertiary','residential','unclassified'"

// wayKind selects the Postpass table a way is read from. Line ways carry their
// geometry as a line, polygon ways as a polygon ring.
type wayKind uint8

const (
	wayKindLine wayKind = iota
	wayKindPolygon
)

// lineWaysSQL selects one page of line ways inside the configured bbox,
// ordered and keyset-paginated by osm_id. The bbox test is exact: && bounds
// the rows through the GiST index and ST_Intersects drops a way whose bounding
// box overlaps but whose line does not enter the envelope. A kept way is
// returned whole, never clipped. The tags column is projected to the keys the
// way classification and projections read.
func (r *Repository) lineWaysSQL(last int64) string {
	env := envelopeExpr(r.bbox)
	return "SELECT l.osm_id AS id,\n" +
		"       w.nodes AS node_ids,\n" +
		"       " + tagProjection("w.tags", r.wayTagKeys()) + ",\n" +
		"       encode(ST_AsBinary(l.geom), 'base64') AS geom\n" +
		"FROM postpass_line l\n" +
		"JOIN planet_osm_ways w ON w.id = l.osm_id\n" +
		"WHERE l.osm_type = 'W'\n" +
		"  AND (w.tags->>'highway' IN (" + cachedHighwayClasses + ")\n" +
		"       OR w.tags ? 'building')\n" +
		"  AND l.geom && " + env + "\n" +
		"  AND ST_Intersects(l.geom, " + env + ")\n" +
		"  AND l.osm_id > " + strconv.FormatInt(last, 10) + "\n" +
		"ORDER BY l.osm_id\n" +
		"LIMIT " + strconv.Itoa(r.pageSize)
}

// polygonWaysSQL selects one page of polygon ways inside the configured bbox,
// ordered and keyset-paginated by osm_id. As in lineWaysSQL, && keeps the GiST
// index bound and ST_Intersects makes the box test exact; the polygon is
// returned whole and the tags column is projected like the line query's.
func (r *Repository) polygonWaysSQL(last int64) string {
	env := envelopeExpr(r.bbox)
	return "SELECT p.osm_id AS id,\n" +
		"       w.nodes AS node_ids,\n" +
		"       " + tagProjection("w.tags", r.wayTagKeys()) + ",\n" +
		"       encode(ST_AsBinary(p.geom), 'base64') AS geom\n" +
		"FROM postpass_polygon p\n" +
		"JOIN planet_osm_ways w ON w.id = p.osm_id\n" +
		"WHERE p.osm_type = 'W'\n" +
		"  AND (w.tags ? 'building'\n" +
		"       OR w.tags->>'highway' IN (" + cachedHighwayClasses + "))\n" +
		"  AND p.geom && " + env + "\n" +
		"  AND ST_Intersects(p.geom, " + env + ")\n" +
		"  AND p.osm_id > " + strconv.FormatInt(last, 10) + "\n" +
		"ORDER BY p.osm_id\n" +
		"LIMIT " + strconv.Itoa(r.pageSize)
}

// classifiedWay is one way with the role the shared classifier assigned.
type classifiedWay struct {
	Object *osm.Way
	Kind   osmrepo.WayKind
}

// iterWays yields the generator's classified ways inside the configured bbox,
// ordered by way id. Line and polygon ways live in different tables, so two
// keyset-paginated id-ordered streams are merged. An id present in both (a
// building also tagged as a highway) is yielded once, from the line stream.
//
// A single malformed way is logged and skipped; HTTP and row-level errors end
// the iteration and are yielded as the second value.
func (r *Repository) iterWays() iter.Seq2[classifiedWay, error] {
	return func(yield func(classifiedWay, error) bool) {
		for way, err := range r.iterMergedWays() {
			if err != nil {
				yield(classifiedWay{}, err)
				return
			}
			if way == nil {
				continue
			}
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

// iterMergedWays yields the decodable ways of both tables in id order.
func (r *Repository) iterMergedWays() iter.Seq2[*osm.Way, error] {
	return func(yield func(*osm.Way, error) bool) {
		ctx := context.Background()

		lineNext, lineStop := iter.Pull2(r.iterWayStream(ctx, wayKindLine, r.lineWaysSQL))
		defer lineStop()
		polyNext, polyStop := iter.Pull2(r.iterWayStream(ctx, wayKindPolygon, r.polygonWaysSQL))
		defer polyStop()

		lineWay, lineOK, lineErr := pullWay(lineNext)
		var (
			polyWay *osm.Way
			polyOK  bool
			polyErr error
		)
		if lineErr == nil {
			polyWay, polyOK, polyErr = pullWay(polyNext)
		}

		for {
			if lineErr != nil {
				yield(nil, lineErr)
				return
			}
			if polyErr != nil {
				yield(nil, polyErr)
				return
			}

			switch {
			case lineOK && (!polyOK || lineWay.ID < polyWay.ID):
				if !yield(lineWay, nil) {
					return
				}
				lineWay, lineOK, lineErr = pullWay(lineNext)
			case polyOK && (!lineOK || polyWay.ID < lineWay.ID):
				if !yield(polyWay, nil) {
					return
				}
				polyWay, polyOK, polyErr = pullWay(polyNext)
			case lineOK && polyOK:
				// The same way in both tables: yield it once and advance both.
				if !yield(lineWay, nil) {
					return
				}
				lineWay, lineOK, lineErr = pullWay(lineNext)
				polyWay, polyOK, polyErr = pullWay(polyNext)
			default:
				return
			}
		}
	}
}

// pullWay advances one way stream; ok is false when the stream is over.
func pullWay(next func() (*osm.Way, error, bool)) (*osm.Way, bool, error) {
	way, err, ok := next()
	if !ok {
		return nil, false, nil
	}
	return way, true, err
}

// iterWayStream yields the decodable ways of one table in id order. Ways that
// cannot be represented are logged and skipped; every row id still advances the
// keyset so pagination cannot loop.
func (r *Repository) iterWayStream(ctx context.Context, kind wayKind, sqlFor func(int64) string) iter.Seq2[*osm.Way, error] {
	return func(yield func(*osm.Way, error) bool) {
		var last int64

		for {
			rows, err := r.query(ctx, sqlFor(last))
			if err != nil {
				yield(nil, err)
				return
			}
			if len(rows) == 0 {
				return
			}

			for _, raw := range rows {
				way, id, err := r.decodeWayRow(raw, kind)
				if err != nil {
					yield(nil, err)
					return
				}
				if id <= last {
					yield(nil, fmt.Errorf("postpass: way ids did not advance: got %d after %d", id, last))
					return
				}
				last = id
				if way == nil {
					continue
				}
				if !yield(way, nil) {
					return
				}
			}

			if len(rows) < r.pageSize {
				return
			}
		}
	}
}

// wayRow is one row of the paginated way queries, with options[geojson]=false.
type wayRow struct {
	ID      int64           `json:"id"`
	NodeIDs json.RawMessage `json:"node_ids"`
	Tags    json.RawMessage `json:"tags"`
	Geom    *string         `json:"geom"`
}

// decodeWayRow decodes one row of a paginated way stream. It returns the row's
// id even when the way is skipped (nil way, already logged) so the caller can
// keep paginating. Only a row that cannot be decoded at all is an error.
func (r *Repository) decodeWayRow(raw json.RawMessage, kind wayKind) (*osm.Way, int64, error) {
	var row wayRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, 0, fmt.Errorf("postpass: decode way row: %w", err)
	}

	tags, err := decodeTags(row.Tags)
	if err != nil {
		r.logger.Warn("postpass: skipping way with malformed tags", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}
	if row.Geom == nil || *row.Geom == "" {
		r.logger.Warn("postpass: skipping way without geometry", "id", row.ID)
		return nil, row.ID, nil
	}

	nodeIDs, err := decodeNodeIDs(row.NodeIDs)
	if err != nil {
		// A building still has its geometry; a road is rejected by the count
		// check in buildWay because the ids are now missing.
		r.logger.Warn("postpass: cannot decode way node ids", "id", row.ID, "error", err)
		nodeIDs = nil
	}

	points, err := r.decodeWayPoints(row.ID, *row.Geom, kind, tags.HasTag("building"))
	if err != nil {
		r.logger.Warn("postpass: skipping way with unusable geometry", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}

	way, err := r.buildWay(row.ID, tags, nodeIDs, points, osmrepo.IsRoadHighway(tags))
	if err != nil {
		r.logger.Warn("postpass: skipping way", "id", row.ID, "error", err)
		return nil, row.ID, nil
	}
	return way, row.ID, nil
}

// decodeWayPoints decodes one way's base64 WKB geometry into the ordered
// vertices the generator consumes. building relaxes a multi-part polygon to
// its first component; any other way must have exactly one component.
func (r *Repository) decodeWayPoints(id int64, encoded string, kind wayKind, building bool) (orb.LineString, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode base64: %w", err)
	}
	geom, err := wkb.Unmarshal(data)
	if err != nil {
		return nil, fmt.Errorf("decode wkb: %w", err)
	}

	if kind == wayKindLine {
		return linePoints(geom)
	}

	points, components, err := polygonPoints(geom)
	if err != nil {
		return nil, err
	}
	if components > 1 {
		if !building {
			return nil, fmt.Errorf("way polygon geometry has %d components, want 1", components)
		}
		r.logger.Warn("postpass: using first polygon of a multi-part building way",
			"id", id, "polygons", components)
	}
	return points, nil
}

// linePoints extracts the single line component of geom.
func linePoints(geom orb.Geometry) (orb.LineString, error) {
	switch g := geom.(type) {
	case orb.LineString:
		return g, nil
	case orb.MultiLineString:
		switch len(g) {
		case 0:
			return nil, fmt.Errorf("empty multi-line geometry")
		case 1:
			return g[0], nil
		default:
			return nil, fmt.Errorf("way line geometry has %d components, want 1", len(g))
		}
	default:
		return nil, fmt.Errorf("way geometry is %T, want LineString or MultiLineString", geom)
	}
}

// polygonPoints returns the exterior ring of a polygon geometry and the number
// of polygon components it had. The ring is returned as stored, including the
// closing vertex.
func polygonPoints(geom orb.Geometry) (orb.LineString, int, error) {
	switch g := geom.(type) {
	case orb.Polygon:
		if len(g) == 0 {
			return nil, 0, fmt.Errorf("empty polygon geometry")
		}
		return orb.LineString(g[0]), 1, nil
	case orb.MultiPolygon:
		if len(g) == 0 {
			return nil, 0, fmt.Errorf("empty multi-polygon geometry")
		}
		if len(g[0]) == 0 {
			return nil, len(g), fmt.Errorf("empty polygon geometry")
		}
		return orb.LineString(g[0][0]), len(g), nil
	default:
		return nil, 0, fmt.Errorf("way geometry is %T, want Polygon or MultiPolygon", geom)
	}
}

// buildWay assembles the osm.Way. A strict way (a cached highway) whose
// geometry does not line up with its OSM node list is rejected so a shifted id
// cannot corrupt the road graph. Other ways keep their coordinates and drop
// the ids; the generator's building path only uses coordinates.
func (r *Repository) buildWay(id int64, tags osm.Tags, nodeIDs []int64, points orb.LineString, strict bool) (*osm.Way, error) {
	if len(points) < 2 {
		return nil, fmt.Errorf("geometry has %d points, want at least 2", len(points))
	}
	if len(nodeIDs) != len(points) {
		if strict {
			return nil, fmt.Errorf("geometry has %d vertices but way has %d nodes", len(points), len(nodeIDs))
		}
		r.logger.Warn("postpass: way node ids do not match its geometry, using coordinates only",
			"id", id, "nodes", len(nodeIDs), "vertices", len(points))
		nodeIDs = nil
	}

	nodes := make(osm.WayNodes, len(points))
	for i, p := range points {
		node := osm.WayNode{Lon: p.X(), Lat: p.Y()}
		if nodeIDs != nil {
			node.ID = osm.NodeID(nodeIDs[i])
		}
		nodes[i] = node
	}

	return &osm.Way{
		ID:      osm.WayID(id),
		Tags:    tags,
		Nodes:   nodes,
		Visible: true,
	}, nil
}

// decodeNodeIDs decodes the planet_osm_ways.nodes column. Postpass can render
// a bigint[] either as a JSON array of numbers (or numeric strings) or as a
// PostgreSQL array literal inside a JSON string, so both forms are accepted.
// A null column yields no ids.
func decodeNodeIDs(raw json.RawMessage) ([]int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var literal string
		if err := json.Unmarshal(trimmed, &literal); err != nil {
			return nil, err
		}
		return parseNodeIDLiteral(literal)
	}
	if trimmed[0] != '[' {
		return nil, fmt.Errorf("unexpected node_ids encoding: %s", truncateBody(trimmed))
	}

	var values []json.RawMessage
	if err := json.Unmarshal(trimmed, &values); err != nil {
		return nil, err
	}
	ids := make([]int64, len(values))
	for i, value := range values {
		id, err := parseInt64(value)
		if err != nil {
			return nil, fmt.Errorf("node_ids[%d]: %w", i, err)
		}
		ids[i] = id
	}
	return ids, nil
}

// parseInt64 parses one JSON number or numeric string.
func parseInt64(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, fmt.Errorf("empty value")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	}
	return strconv.ParseInt(string(trimmed), 10, 64)
}

// parseNodeIDLiteral parses a PostgreSQL array literal such as {1,2,3}.
func parseNodeIDLiteral(literal string) ([]int64, error) {
	literal = strings.TrimSpace(literal)
	if !strings.HasPrefix(literal, "{") || !strings.HasSuffix(literal, "}") {
		return nil, fmt.Errorf("malformed node id array %q", literal)
	}
	body := strings.TrimSpace(literal[1 : len(literal)-1])
	if body == "" {
		return nil, nil
	}

	parts := strings.Split(body, ",")
	ids := make([]int64, len(parts))
	for i, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), `"`)
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("node id array element %d: %w", i, err)
		}
		ids[i] = id
	}
	return ids, nil
}
