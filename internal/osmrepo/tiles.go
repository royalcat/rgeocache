package osmrepo

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/paulmach/orb"
)

// Tile planning defaults and limits. The depth and span bounds keep a plan
// finite even when the source reports a huge workload for every candidate.
const (
	// DefaultTileMaxElements is the default maximum workload of one tile.
	DefaultTileMaxElements int64 = 1_000_000
	// DefaultMaxTileDepth is the default quadrant recursion depth.
	DefaultMaxTileDepth = 8
	// MaxTileDepth caps TileOptions.MaxDepth: the planner never recurses
	// deeper, whatever the source counts say.
	MaxTileDepth = 16
	// DefaultMinTileSpan is the default minimum tile span in degrees.
	DefaultMinTileSpan = 0.001
)

// Tile is one independently generatable piece of a repository's area, with the
// counts of the source streams inside it.
type Tile struct {
	BBox   orb.Bound
	Counts Counts
}

// TileOptions control how a tile plan splits the configured area.
type TileOptions struct {
	// MaxElements is the maximum workload a tile may carry, measured with
	// Counts.Work. It is required to be positive.
	MaxElements int64
	// MaxDepth is the maximum quadrant recursion depth. Zero selects
	// DefaultMaxTileDepth; the value is clamped to 1..MaxTileDepth.
	MaxDepth int
	// MinSpan is the smallest longitude or latitude span in degrees a tile
	// may have: a tile with either span at or below it is not split further.
	// Zero selects DefaultMinTileSpan; a negative or non-finite value is an
	// error.
	MinSpan float64
}

// Normalize validates the options and fills in their defaults. PlanTiles
// applies it; a source that cannot split spatially, such as PBF, calls it
// directly so every implementation rejects the same options.
func (o TileOptions) Normalize() (TileOptions, error) {
	if o.MaxElements <= 0 {
		return TileOptions{}, fmt.Errorf("tile options: MaxElements must be positive, got %d", o.MaxElements)
	}
	if o.MinSpan < 0 || math.IsNaN(o.MinSpan) || math.IsInf(o.MinSpan, 0) {
		return TileOptions{}, fmt.Errorf(
			"tile options: MinSpan must be a finite non-negative number of degrees, got %v", o.MinSpan)
	}
	switch {
	case o.MaxDepth == 0:
		o.MaxDepth = DefaultMaxTileDepth
	case o.MaxDepth < 1:
		o.MaxDepth = 1
	case o.MaxDepth > MaxTileDepth:
		o.MaxDepth = MaxTileDepth
	}
	if o.MinSpan == 0 {
		o.MinSpan = DefaultMinTileSpan
	}
	return o, nil
}

// TilePlanner splits a repository's configured area into tiles that can be
// generated independently. Every Repository implements it.
type TilePlanner interface {
	// PlanTiles returns the leaf tiles of the planned area, nearest first
	// along longitude then latitude. It is read-only: it counts source
	// objects for the candidate bounding boxes and creates no spool or cache.
	PlanTiles(TileOptions) ([]Tile, error)
}

// A Repository is also a TilePlanner.
var _ TilePlanner = (Repository)(nil)

// PlanTiles splits root into quadrant tiles until every tile's workload fits
// MaxElements, the recursion reaches MaxDepth, or a span reaches MinSpan.
//
// count measures one candidate bounding box with the source's own counts. It
// is called once per candidate: the root, then each of the four quadrants of
// every tile that has to split. The planner returns the leaf tiles and their
// counts; a tile with a zero Work is dropped instead of becoming an empty CI
// job.
//
// Counts are approximations (the sources count objects that overlap a tile,
// not objects that classify after a full scan). Zone and translation relations
// never influence the split; see Counts.Work.
func PlanTiles(root orb.Bound, opts TileOptions, count func(orb.Bound) (Counts, error)) ([]Tile, error) {
	if count == nil {
		return nil, errors.New("tile planner: count function is nil")
	}
	if err := validateTileRoot(root); err != nil {
		return nil, err
	}
	opts, err := opts.Normalize()
	if err != nil {
		return nil, err
	}

	var tiles []Tile
	if err := planTile(root, 0, opts, count, &tiles); err != nil {
		return nil, err
	}

	slices.SortFunc(tiles, func(a, b Tile) int {
		if c := cmp.Compare(a.BBox.Min.X(), b.BBox.Min.X()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.BBox.Min.Y(), b.BBox.Min.Y()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.BBox.Max.X(), b.BBox.Max.X()); c != 0 {
			return c
		}
		return cmp.Compare(a.BBox.Max.Y(), b.BBox.Max.Y())
	})
	return tiles, nil
}

// planTile counts one candidate and either appends it as a leaf or recurses
// into its four quadrants.
func planTile(b orb.Bound, depth int, opts TileOptions, count func(orb.Bound) (Counts, error), out *[]Tile) error {
	counts, err := count(b)
	if err != nil {
		return fmt.Errorf("tile planner: count %s: %w", formatTileBounds(b), err)
	}

	lonSpan := b.Max.X() - b.Min.X()
	latSpan := b.Max.Y() - b.Min.Y()
	work := counts.Work()
	if work <= opts.MaxElements || depth >= opts.MaxDepth ||
		lonSpan <= opts.MinSpan || latSpan <= opts.MinSpan {
		if work > 0 {
			*out = append(*out, Tile{BBox: b, Counts: counts})
		}
		return nil
	}

	midX := b.Min.X() + lonSpan/2
	midY := b.Min.Y() + latSpan/2
	if !(b.Min.X() < midX && midX < b.Max.X() && b.Min.Y() < midY && midY < b.Max.Y()) {
		// The midpoint is not representable strictly inside the tile (a
		// float precision edge); treat the tile as atomic rather than
		// recursing on a degenerate box.
		if work > 0 {
			*out = append(*out, Tile{BBox: b, Counts: counts})
		}
		return nil
	}

	quadrants := [4]orb.Bound{
		{Min: orb.Point{b.Min.X(), b.Min.Y()}, Max: orb.Point{midX, midY}},
		{Min: orb.Point{midX, b.Min.Y()}, Max: orb.Point{b.Max.X(), midY}},
		{Min: orb.Point{b.Min.X(), midY}, Max: orb.Point{midX, b.Max.Y()}},
		{Min: orb.Point{midX, midY}, Max: orb.Point{b.Max.X(), b.Max.Y()}},
	}
	for _, q := range quadrants {
		if err := planTile(q, depth+1, opts, count, out); err != nil {
			return err
		}
	}
	return nil
}

// validateTileRoot rejects a root that cannot be split into meaningful tiles.
func validateTileRoot(b orb.Bound) error {
	for _, c := range []struct {
		name  string
		value float64
	}{
		{"min lon", b.Min.X()},
		{"min lat", b.Min.Y()},
		{"max lon", b.Max.X()},
		{"max lat", b.Max.Y()},
	} {
		if math.IsNaN(c.value) || math.IsInf(c.value, 0) {
			return fmt.Errorf("tile planner: bbox %s is not finite", c.name)
		}
	}
	if !(b.Min.X() < b.Max.X()) {
		return fmt.Errorf("tile planner: bbox min lon %v must be less than max lon %v", b.Min.X(), b.Max.X())
	}
	if !(b.Min.Y() < b.Max.Y()) {
		return fmt.Errorf("tile planner: bbox min lat %v must be less than max lat %v", b.Min.Y(), b.Max.Y())
	}
	return nil
}

// formatTileBounds renders a bbox for error messages.
func formatTileBounds(b orb.Bound) string {
	return fmt.Sprintf("[%v,%v,%v,%v]", b.Min.X(), b.Min.Y(), b.Max.X(), b.Max.Y())
}
