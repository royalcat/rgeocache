package osmrepo

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/paulmach/orb"
)

func testBound(minLon, minLat, maxLon, maxLat float64) orb.Bound {
	return orb.Bound{Min: orb.Point{minLon, minLat}, Max: orb.Point{maxLon, maxLat}}
}

func TestCountsWork(t *testing.T) {
	c := Counts{
		AddressNodes:         1,
		RoadWays:             2,
		BuildingWays:         3,
		ZoneRelations:        100,
		BuildingRelations:    4,
		AreaRelations:        5,
		TranslationRelations: 1000,
	}
	if got, want := c.Work(), int64(15); got != want {
		t.Errorf("Work = %d, want %d (zones and translations are excluded)", got, want)
	}
}

func TestTileOptionsNormalize(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		got, err := (TileOptions{MaxElements: 5}).Normalize()
		if err != nil {
			t.Fatalf("Normalize: %v", err)
		}
		if got.MaxDepth != DefaultMaxTileDepth {
			t.Errorf("MaxDepth = %d, want %d", got.MaxDepth, DefaultMaxTileDepth)
		}
		if got.MinSpan != DefaultMinTileSpan {
			t.Errorf("MinSpan = %v, want %v", got.MinSpan, DefaultMinTileSpan)
		}
		if got.MaxElements != 5 {
			t.Errorf("MaxElements = %d, want 5", got.MaxElements)
		}
	})

	t.Run("depth clamped", func(t *testing.T) {
		for _, tc := range []struct {
			in   int
			want int
		}{
			{-5, 1},
			{1, 1},
			{MaxTileDepth, MaxTileDepth},
			{MaxTileDepth + 1, MaxTileDepth},
		} {
			got, err := (TileOptions{MaxElements: 1, MaxDepth: tc.in}).Normalize()
			if err != nil {
				t.Fatalf("Normalize(MaxDepth=%d): %v", tc.in, err)
			}
			if got.MaxDepth != tc.want {
				t.Errorf("MaxDepth %d normalized to %d, want %d", tc.in, got.MaxDepth, tc.want)
			}
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for name, opts := range map[string]TileOptions{
			"zero max elements":     {},
			"negative max elements": {MaxElements: -1},
			"negative min span":     {MaxElements: 1, MinSpan: -0.5},
			"NaN min span":          {MaxElements: 1, MinSpan: math.NaN()},
			"infinite min span":     {MaxElements: 1, MinSpan: math.Inf(1)},
		} {
			t.Run(name, func(t *testing.T) {
				if _, err := opts.Normalize(); err == nil {
					t.Fatalf("Normalize(%+v) succeeded, want an error", opts)
				}
			})
		}
	})
}

func TestPlanTilesSplitsOverBudget(t *testing.T) {
	root := testBound(0, 0, 4, 4)
	calls := 0
	count := func(b orb.Bound) (Counts, error) {
		calls++
		if b == root {
			return Counts{AddressNodes: 100}, nil
		}
		return Counts{AddressNodes: 1}, nil
	}

	tiles, err := PlanTiles(root, TileOptions{MaxElements: 10}, count)
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	want := []orb.Bound{
		testBound(0, 0, 2, 2),
		testBound(0, 2, 2, 4),
		testBound(2, 0, 4, 2),
		testBound(2, 2, 4, 4),
	}
	if len(tiles) != len(want) {
		t.Fatalf("got %d tiles, want %d: %+v", len(tiles), len(want), tiles)
	}
	for i, tile := range tiles {
		if tile.BBox != want[i] {
			t.Errorf("tile %d bbox = %v, want %v", i, tile.BBox, want[i])
		}
		if tile.Counts.AddressNodes != 1 {
			t.Errorf("tile %d counts = %+v, want the quadrant count", i, tile.Counts)
		}
	}
	if calls != 5 {
		t.Errorf("count calls = %d, want 5 (root and four quadrants)", calls)
	}

	// The order is Min.X then Min.Y, not recursion order.
	sorted := slices.IsSortedFunc(tiles, func(a, b Tile) int {
		if a.BBox.Min.X() < b.BBox.Min.X() {
			return -1
		}
		if a.BBox.Min.X() > b.BBox.Min.X() {
			return 1
		}
		return 0
	})
	if !sorted {
		t.Errorf("tiles are not sorted by Min.X: %+v", tiles)
	}
}

func TestPlanTilesStopsAtMaxDepth(t *testing.T) {
	root := testBound(0, 0, 4, 4)
	calls := 0
	count := func(orb.Bound) (Counts, error) {
		calls++
		return Counts{AddressNodes: 100}, nil
	}

	tiles, err := PlanTiles(root, TileOptions{MaxElements: 10, MaxDepth: 2, MinSpan: 0}, count)
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	if len(tiles) != 16 {
		t.Fatalf("got %d tiles, want 16 (4^2)", len(tiles))
	}
	if calls != 1+4+16 {
		t.Errorf("count calls = %d, want 21 (root, depth 1, depth 2)", calls)
	}
	for _, tile := range tiles {
		if span := tile.BBox.Max.X() - tile.BBox.Min.X(); span != 1 {
			t.Errorf("tile %v has lon span %v, want 1", tile.BBox, span)
		}
	}
	// A deeper limit must not change the result beyond the depth cap.
	clamped, err := PlanTiles(root, TileOptions{MaxElements: 10, MaxDepth: 99, MinSpan: 0.5}, count)
	if err != nil {
		t.Fatalf("PlanTiles with a huge depth: %v", err)
	}
	if len(clamped) != 64 {
		t.Errorf("got %d tiles at MinSpan 0.5, want 64 (4^3)", len(clamped))
	}
}

func TestPlanTilesStopsAtMinSpan(t *testing.T) {
	root := testBound(0, 0, 4, 4)
	count := func(orb.Bound) (Counts, error) {
		return Counts{AddressNodes: 100}, nil
	}

	tiles, err := PlanTiles(root, TileOptions{MaxElements: 10, MaxDepth: 16, MinSpan: 1}, count)
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	if len(tiles) != 16 {
		t.Fatalf("got %d tiles, want 16 (root 4 degrees, two splits)", len(tiles))
	}
	for _, tile := range tiles {
		if span := tile.BBox.Max.X() - tile.BBox.Min.X(); span != 1 {
			t.Errorf("tile %v has lon span %v, want the MinSpan boundary 1", tile.BBox, span)
		}
	}
}

func TestPlanTilesSkipsEmptyTiles(t *testing.T) {
	root := testBound(0, 0, 2, 2)
	count := func(b orb.Bound) (Counts, error) {
		if b == root {
			return Counts{AddressNodes: 100}, nil
		}
		// The north-west quadrant has no data.
		if b == testBound(0, 1, 1, 2) {
			return Counts{}, nil
		}
		return Counts{AddressNodes: 1}, nil
	}

	tiles, err := PlanTiles(root, TileOptions{MaxElements: 10}, count)
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	if len(tiles) != 3 {
		t.Fatalf("got %d tiles, want 3 (the empty quadrant is dropped): %+v", len(tiles), tiles)
	}
	for _, tile := range tiles {
		if tile.Counts.Work() == 0 {
			t.Errorf("tile %v carries a zero workload", tile.BBox)
		}
	}
}

func TestPlanTilesEmptyRepository(t *testing.T) {
	tiles, err := PlanTiles(testBound(0, 0, 1, 1), TileOptions{MaxElements: 1}, func(orb.Bound) (Counts, error) {
		return Counts{}, nil
	})
	if err != nil {
		t.Fatalf("PlanTiles: %v", err)
	}
	if len(tiles) != 0 {
		t.Fatalf("tiles = %+v, want none", tiles)
	}
}

func TestPlanTilesCountError(t *testing.T) {
	root := testBound(0, 0, 4, 4)
	sentinel := errors.New("endpoint down")
	_, err := PlanTiles(root, TileOptions{MaxElements: 10}, func(b orb.Bound) (Counts, error) {
		if b == root {
			return Counts{AddressNodes: 100}, nil
		}
		return Counts{}, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want the count error", err)
	}
	if !strings.Contains(err.Error(), "[0,0,2,2]") {
		t.Errorf("err = %v, want the failing tile bbox", err)
	}
}

func TestPlanTilesRejectsBadRoot(t *testing.T) {
	count := func(orb.Bound) (Counts, error) { return Counts{}, nil }
	for name, root := range map[string]orb.Bound{
		"inverted lon": {Min: orb.Point{2, 0}, Max: orb.Point{1, 1}},
		"inverted lat": {Min: orb.Point{0, 2}, Max: orb.Point{1, 1}},
		"NaN":          {Min: orb.Point{math.NaN(), 0}, Max: orb.Point{1, 1}},
		"infinite":     {Min: orb.Point{0, 0}, Max: orb.Point{math.Inf(1), 1}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PlanTiles(root, TileOptions{MaxElements: 1}, count); err == nil {
				t.Fatalf("PlanTiles(%v) succeeded, want an error", root)
			}
		})
	}
}

func TestPlanTilesNilCount(t *testing.T) {
	if _, err := PlanTiles(testBound(0, 0, 1, 1), TileOptions{MaxElements: 1}, nil); err == nil {
		t.Fatal("PlanTiles with a nil count succeeded, want an error")
	}
}
