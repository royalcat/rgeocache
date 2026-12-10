package overpass

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Counts implements osmrepo.Repository. It issues one `out count` query per
// stream the generator consumes and maps the totals to the matching field:
// address nodes, road ways, building ways, building relations, area relations
// and, when Config.Locale is set, translation relations. The result is cached,
// including failures, so the progress stages that ask cannot repeat the queries.
//
// ZoneRelations is left at zero: zones are discovered through is_in sampling
// and the expanded margin query, not by a single selector, so there is no cheap
// count that matches what IterZones yields. A zero total makes the progress
// counter report an unknown size, which is acceptable.
//
// Each stream is counted by its own query, so one failing stream does not
// discard the others: the failure is logged and the affected field stays zero.
// The bbox applies to every stream except translations, which are global for
// the same reason as their iterator. Counts are exact for the matched objects
// but the iterators can still skip a malformed object of that kind, so a count
// is a slight overestimate of what the generator will consume.
func (r *Repository) Counts() osmrepo.Counts {
	r.countsOnce.Do(func() {
		r.counts = r.loadCounts(context.Background())
	})
	return r.counts
}

// countNumbers are the totals of one `out count` element. Overpass reports
// every type's count in the element's tags; the fields that do not apply to a
// query are zero.
type countNumbers struct {
	Nodes     int64
	Ways      int64
	Relations int64
	Areas     int64
	Total     int64
}

// countElement is the JSON shape of an `out count` result element:
//
//	{"type":"count","id":0,"tags":{"nodes":"5","ways":"0","relations":"0","total":"5"}}
type countElement struct {
	Type string            `json:"type"`
	Tags map[string]string `json:"tags"`
}

// numbers parses the element's tag totals. An absent tag is zero; a tag that
// is not a decimal integer is an error, because it means the endpoint answered
// with a shape this package does not understand.
func (el countElement) numbers() (countNumbers, error) {
	var n countNumbers
	fields := []struct {
		name string
		dst  *int64
	}{
		{"nodes", &n.Nodes},
		{"ways", &n.Ways},
		{"relations", &n.Relations},
		{"areas", &n.Areas},
		{"total", &n.Total},
	}

	for _, field := range fields {
		value, ok := el.Tags[field.name]
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return countNumbers{}, fmt.Errorf("overpass: count tag %q is not an integer: %w", field.name, err)
		}
		*field.dst = v
	}
	return n, nil
}

// loadCounts runs the count queries. A failed stream is logged and left zero;
// the remaining streams are still counted.
func (r *Repository) loadCounts(ctx context.Context) osmrepo.Counts {
	var counts osmrepo.Counts

	// ZoneRelations has no cheap count; see Counts.
	counts.AddressNodes = r.countField(ctx, "address nodes", r.addressNodesCountQuery(),
		func(n countNumbers) int64 { return n.Nodes })
	counts.RoadWays = r.countField(ctx, "road ways", r.roadWaysCountQuery(),
		func(n countNumbers) int64 { return n.Ways })
	counts.BuildingWays = r.countField(ctx, "building ways", r.buildingWaysCountQuery(),
		func(n countNumbers) int64 { return n.Ways })
	counts.BuildingRelations = r.countField(ctx, "building relations", r.buildingRelationsCountQuery(),
		func(n countNumbers) int64 { return n.Relations })
	counts.AreaRelations = r.countField(ctx, "area relations", r.areaRelationsCountQuery(),
		func(n countNumbers) int64 { return n.Relations })
	if r.locale != "" {
		counts.TranslationRelations = r.countField(ctx, "translation relations", r.translationsCountQuery(),
			func(n countNumbers) int64 { return n.Relations })
	}

	return counts
}

// countField runs one count query and picks the wanted total. A query or decode
// error is logged and reported as zero so a broken count never fails the run.
func (r *Repository) countField(ctx context.Context, stream, ql string, pick func(countNumbers) int64) int64 {
	elements, err := r.query(ctx, ql)
	if err != nil {
		r.logger.Warn("overpass: count query failed, keeping zero for the stream",
			"stream", stream, "error", err)
		return 0
	}
	numbers, err := decodeCount(elements)
	if err != nil {
		r.logger.Warn("overpass: count response unusable, keeping zero for the stream",
			"stream", stream, "error", err)
		return 0
	}
	return pick(numbers)
}

// decodeCount returns the totals of the count element in an `out count`
// response. Elements of another type are ignored; a response without a count
// element is an error.
func decodeCount(elements []json.RawMessage) (countNumbers, error) {
	for i, raw := range elements {
		var el countElement
		if err := json.Unmarshal(raw, &el); err != nil {
			return countNumbers{}, fmt.Errorf("overpass: decode count element %d: %w", i, err)
		}
		if el.Type != "count" {
			continue
		}
		numbers, err := el.numbers()
		if err != nil {
			return countNumbers{}, err
		}
		return numbers, nil
	}
	return countNumbers{}, fmt.Errorf("overpass: count response has no count element")
}
