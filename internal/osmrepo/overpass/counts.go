package overpass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Counts implements osmrepo.RawRepository. It issues one `out count` query per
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
	counts, _ := r.cachedCounts()
	return counts
}

// cachedCounts runs the root count once. The error is kept next to the partial
// result so PlanTiles can fail on a broken count while Counts keeps its
// progress-only contract.
func (r *Repository) cachedCounts() (osmrepo.Counts, error) {
	r.countsOnce.Do(func() {
		counts, err := r.loadCountsAt(context.Background(), r.bbox, true)
		r.counts = counts
		if err != nil {
			r.countsErr = err
			r.logger.Warn("overpass: count query failed, reporting zero for the affected streams",
				"error", err)
		}
	})
	return r.counts, r.countsErr
}

// PlanTiles implements osmrepo.RawRepository. It splits Config.BBox into tiles
// whose approximate workload (osmrepo.Counts.Work) fits TileOptions.
//
// Every candidate tile is measured with the count queries for that bbox. The
// root bbox reuses the Counts once-cache, and child results are cached per
// bbox, so a plan never counts the same tile twice. Child counts deliberately
// omit the global translation stream: translations are one repository-wide
// stream (and excluded from Work anyway), so repeating the global query for
// every tile would only add cost. ZoneRelations stays zero as in Counts.
//
// Unlike Counts, which leaves a failed stream at zero, PlanTiles returns the
// error: a plan built from silently zero counts would put the whole area in one
// tile.
func (r *Repository) PlanTiles(opts osmrepo.TileOptions) ([]osmrepo.Tile, error) {
	return osmrepo.PlanTiles(r.bbox, opts, func(b orb.Bound) (osmrepo.Counts, error) {
		return r.countTile(b)
	})
}

// tileCount is one cached plan count, including a failure so a plan does not
// retry a tile the endpoint rejected.
type tileCount struct {
	counts osmrepo.Counts
	err    error
}

// countTile measures one candidate tile, caching the result per bbox.
func (r *Repository) countTile(b orb.Bound) (osmrepo.Counts, error) {
	if b == r.bbox {
		return r.cachedCounts()
	}

	key := countKey(b)
	r.planMu.Lock()
	cached, ok := r.planCounts[key]
	r.planMu.Unlock()
	if ok {
		return cached.counts, cached.err
	}

	counts, err := r.loadCountsAt(context.Background(), b, false)

	r.planMu.Lock()
	if r.planCounts == nil {
		r.planCounts = make(map[string]tileCount)
	}
	r.planCounts[key] = tileCount{counts: counts, err: err}
	r.planMu.Unlock()
	return counts, err
}

// countKey identifies a tile bbox in the plan count cache. FormatFloat with
// -1 precision round-trips every finite float64 exactly.
func countKey(b orb.Bound) string {
	return strconv.FormatFloat(b.Min.X(), 'g', -1, 64) + "," +
		strconv.FormatFloat(b.Min.Y(), 'g', -1, 64) + "," +
		strconv.FormatFloat(b.Max.X(), 'g', -1, 64) + "," +
		strconv.FormatFloat(b.Max.Y(), 'g', -1, 64)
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

// loadCountsAt runs the count queries for b. Every stream is attempted; a
// failed stream is left at zero in the returned partial counts and its error is
// joined into the second result. Counts logs that error and keeps the partial
// result; PlanTiles propagates it.
func (r *Repository) loadCountsAt(ctx context.Context, b orb.Bound, includeTranslations bool) (osmrepo.Counts, error) {
	var counts osmrepo.Counts
	var errs []error

	count := func(stream, ql string, pick func(countNumbers) int64) int64 {
		n, err := r.countField(ctx, stream, ql, pick)
		if err != nil {
			errs = append(errs, err)
			return 0
		}
		return n
	}

	// ZoneRelations has no cheap count; see Counts.
	counts.AddressNodes = count("address nodes", r.addressNodesCountQuery(b),
		func(n countNumbers) int64 { return n.Nodes })
	counts.RoadWays = count("road ways", r.roadWaysCountQuery(b),
		func(n countNumbers) int64 { return n.Ways })
	counts.BuildingWays = count("building ways", r.buildingWaysCountQuery(b),
		func(n countNumbers) int64 { return n.Ways })
	counts.BuildingRelations = count("building relations", r.buildingRelationsCountQuery(b),
		func(n countNumbers) int64 { return n.Relations })
	counts.AreaRelations = count("area relations", r.areaRelationsCountQuery(b),
		func(n countNumbers) int64 { return n.Relations })
	if includeTranslations && r.locale != "" {
		counts.TranslationRelations = count("translation relations", r.translationsCountQuery(),
			func(n countNumbers) int64 { return n.Relations })
	}

	return counts, errors.Join(errs...)
}

// countField runs one count query and picks the wanted total. An error carries
// the stream name and is returned instead of being logged, so the caller can
// decide between a zero and a failed plan.
func (r *Repository) countField(ctx context.Context, stream, ql string, pick func(countNumbers) int64) (int64, error) {
	elements, err := r.query(ctx, ql)
	if err != nil {
		return 0, fmt.Errorf("overpass: %s count query: %w", stream, err)
	}
	numbers, err := decodeCount(elements)
	if err != nil {
		return 0, fmt.Errorf("overpass: %s count response: %w", stream, err)
	}
	return pick(numbers), nil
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
