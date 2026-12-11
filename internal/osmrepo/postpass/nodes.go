package postpass

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"sort"
	"strconv"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// nodesSQL selects one page of address nodes inside the configured bbox,
// ordered and keyset-paginated by osm_id. The tags column is projected to the
// keys the classification and the address-point projection read.
func (r *Repository) nodesSQL(last int64) string {
	return "SELECT osm_id AS id,\n" +
		"       ST_X(geom) AS lon,\n" +
		"       ST_Y(geom) AS lat,\n" +
		"       " + tagProjection("tags", r.addressTagKeys()) + "\n" +
		"FROM postpass_point\n" +
		"WHERE tags ? 'addr:housenumber'\n" +
		"  AND tags ? 'addr:street'\n" +
		"  AND tags ? 'building'\n" +
		"  AND geom && " + envelopeExpr(r.bbox) + "\n" +
		"  AND osm_id > " + strconv.FormatInt(last, 10) + "\n" +
		"ORDER BY osm_id\n" +
		"LIMIT " + strconv.Itoa(r.pageSize)
}

// sqlFloat renders a float for SQL without an exponent.
func sqlFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// envelopeExpr renders the configured bbox as a PostGIS envelope in EPSG:4326.
func envelopeExpr(b orb.Bound) string {
	return "ST_MakeEnvelope(" +
		sqlFloat(b.Min.X()) + "," +
		sqlFloat(b.Min.Y()) + "," +
		sqlFloat(b.Max.X()) + "," +
		sqlFloat(b.Max.Y()) + ",4326)"
}

// IterAddressNodes yields the address nodes inside the configured bbox,
// ordered by osm_id. Pages are fetched one at a time; the iterator stops on the
// first short page or on the first error, which is yielded as the second value.
func (r *Repository) IterAddressNodes() iter.Seq2[*osm.Node, error] {
	return func(yield func(*osm.Node, error) bool) {
		ctx := context.Background()
		var last int64

		for {
			rows, err := r.query(ctx, r.nodesSQL(last))
			if err != nil {
				yield(nil, err)
				return
			}
			if len(rows) == 0 {
				return
			}

			for _, row := range rows {
				node, id, err := decodeNode(row)
				if err != nil {
					yield(nil, err)
					return
				}
				if id <= last {
					yield(nil, fmt.Errorf("postpass: node ids did not advance: got %d after %d", id, last))
					return
				}
				last = id
				if !yield(node, nil) {
					return
				}
			}

			if len(rows) < r.pageSize {
				return
			}
		}
	}
}

// nodeRow is one row of the node queries, with options[geojson]=false.
type nodeRow struct {
	ID   int64           `json:"id"`
	Lon  float64         `json:"lon"`
	Lat  float64         `json:"lat"`
	Tags json.RawMessage `json:"tags"`
}

func decodeNode(raw json.RawMessage) (*osm.Node, int64, error) {
	var row nodeRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, 0, fmt.Errorf("postpass: decode node row: %w", err)
	}
	tags, err := decodeTags(row.Tags)
	if err != nil {
		return nil, 0, fmt.Errorf("postpass: decode node %d tags: %w", row.ID, err)
	}
	node := &osm.Node{
		ID:      osm.NodeID(row.ID),
		Lon:     row.Lon,
		Lat:     row.Lat,
		Visible: true,
		Tags:    tags,
	}
	return node, row.ID, nil
}

// decodeTags converts a Postpass tags object into osm.Tags. Values are
// stringified; null values and non-scalar values are skipped. Tags are sorted
// by key so that a row always produces the same slice.
func decodeTags(raw json.RawMessage) (osm.Tags, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	tags := make(osm.Tags, 0, len(values))
	for key, rawValue := range values {
		value, ok := tagValueString(rawValue)
		if !ok {
			continue
		}
		tags = append(tags, osm.Tag{Key: key, Value: value})
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].Key < tags[j].Key })
	return tags, nil
}

// tagValueString converts one JSON scalar tag value to a string. The second
// result is false for null and for values that are not scalars.
func tagValueString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return s, true
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return "", false
		}
		return strconv.FormatBool(b), true
	default:
		var n json.Number
		if err := json.Unmarshal(trimmed, &n); err != nil {
			return "", false
		}
		f, err := n.Float64()
		if err != nil {
			return "", false
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	}
}
