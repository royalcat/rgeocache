package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

var planEnvelopePattern = regexp.MustCompile(
	`ST_MakeEnvelope\(([-0-9.eE+]+),([-0-9.eE+]+),([-0-9.eE+]+),([-0-9.eE+]+),4326\)`)

// planEnvelopeFromSQL extracts the tile bbox a counts query was built for.
func planEnvelopeFromSQL(data string) (orb.Bound, error) {
	match := planEnvelopePattern.FindStringSubmatch(data)
	if match == nil {
		return orb.Bound{}, fmt.Errorf("no ST_MakeEnvelope in %q", data)
	}
	values := make([]float64, 4)
	for i := range values {
		v, err := strconv.ParseFloat(match[i+1], 64)
		if err != nil {
			return orb.Bound{}, fmt.Errorf("parse envelope coordinate %q: %w", match[i+1], err)
		}
		values[i] = v
	}
	return orb.Bound{
		Min: orb.Point{values[0], values[1]},
		Max: orb.Point{values[2], values[3]},
	}, nil
}

// tilePlanCounts is the JSON counts object of one planned tile.
type tilePlanCounts struct {
	AddressNodes         int64 `json:"address_nodes"`
	RoadWays             int64 `json:"road_ways"`
	BuildingWays         int64 `json:"building_ways"`
	ZoneRelations        int64 `json:"zone_relations"`
	BuildingRelations    int64 `json:"building_relations"`
	AreaRelations        int64 `json:"area_relations"`
	TranslationRelations int64 `json:"translation_relations"`
}

// tilePlan is the stdout document of --plan-tiles.
type tilePlan struct {
	Tiles []struct {
		MinLon float64        `json:"min_lon"`
		MinLat float64        `json:"min_lat"`
		MaxLon float64        `json:"max_lon"`
		MaxLat float64        `json:"max_lat"`
		Counts tilePlanCounts `json:"counts"`
	} `json:"tiles"`
}

func TestWriteTilePlanShape(t *testing.T) {
	tiles := []osmrepo.Tile{{
		BBox: orb.Bound{Min: orb.Point{-0.1278, 51.5074}, Max: orb.Point{-0.12, 51.512}},
		Counts: osmrepo.Counts{
			AddressNodes:         11,
			RoadWays:             7,
			BuildingWays:         5,
			ZoneRelations:        4,
			BuildingRelations:    3,
			AreaRelations:        2,
			TranslationRelations: 1,
		},
	}}

	var buf bytes.Buffer
	if err := writeTilePlan(&buf, tiles); err != nil {
		t.Fatalf("writeTilePlan: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("stdout is not pure JSON: %v\n%s", err, buf.String())
	}
	if len(doc) != 1 {
		t.Fatalf("document keys = %v, want only tiles", doc)
	}
	items, ok := doc["tiles"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("tiles = %v, want one entry", doc["tiles"])
	}
	tile, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("tile = %v, want an object", items[0])
	}

	wantTileKeys := []string{"min_lon", "min_lat", "max_lon", "max_lat", "counts"}
	if len(tile) != len(wantTileKeys) {
		t.Errorf("tile keys = %v, want %v", tile, wantTileKeys)
	}
	for _, key := range wantTileKeys {
		if _, ok := tile[key]; !ok {
			t.Errorf("tile has no %q key: %v", key, tile)
		}
	}
	if got := tile["min_lon"]; got != -0.1278 {
		t.Errorf("min_lon = %v, want -0.1278", got)
	}
	if got := tile["min_lat"]; got != 51.5074 {
		t.Errorf("min_lat = %v, want 51.5074", got)
	}
	if got := tile["max_lon"]; got != -0.12 {
		t.Errorf("max_lon = %v, want -0.12", got)
	}
	if got := tile["max_lat"]; got != 51.512 {
		t.Errorf("max_lat = %v, want 51.512", got)
	}

	counts, ok := tile["counts"].(map[string]any)
	if !ok {
		t.Fatalf("counts = %v, want an object", tile["counts"])
	}
	wantCounts := map[string]float64{
		"address_nodes":         11,
		"road_ways":             7,
		"building_ways":         5,
		"zone_relations":        4,
		"building_relations":    3,
		"area_relations":        2,
		"translation_relations": 1,
	}
	if len(counts) != len(wantCounts) {
		t.Errorf("count keys = %v, want %v", counts, wantCounts)
	}
	for key, want := range wantCounts {
		if got := counts[key]; got != want {
			t.Errorf("counts[%q] = %v, want %v", key, got, want)
		}
	}

	// An empty plan is still a JSON array, not null.
	buf.Reset()
	if err := writeTilePlan(&buf, nil); err != nil {
		t.Fatalf("writeTilePlan(nil): %v", err)
	}
	var empty struct {
		Tiles []any `json:"tiles"`
	}
	if err := json.Unmarshal(buf.Bytes(), &empty); err != nil {
		t.Fatalf("empty plan is not valid JSON: %v", err)
	}
	if empty.Tiles == nil || len(empty.Tiles) != 0 {
		t.Errorf("empty plan tiles = %v, want []", empty.Tiles)
	}
}

// planTestServer answers Postpass count queries: the root bbox carries a
// workload over the budget, every child a tiny one.
func planTestServer(t *testing.T, root orb.Bound) *httptest.Server {
	t.Helper()
	const (
		rootRow = `{"address_nodes":100,"road_ways":1,"building_ways":1,"zone_relations":7,` +
			`"building_relations":1,"area_relations":1,"translation_relations":0}`
		childRow = `{"address_nodes":2,"road_ways":0,"building_ways":0,"zone_relations":0,` +
			`"building_relations":0,"area_relations":0,"translation_relations":0}`
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b, err := planEnvelopeFromSQL(r.PostForm.Get("data"))
		if err != nil {
			t.Errorf("%v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		row := childRow
		if b == root {
			row = rootRow
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w,
			`{"postpass_properties":{"timestamp":"2026-01-02T03:04:05Z"},"result":[%s]}`, row)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runApp runs the CLI with captured writers.
func runApp(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	app := newApp()
	var out, errOut bytes.Buffer
	app.Writer = &out
	app.ErrWriter = &errOut
	err = app.Run(context.Background(), append([]string{"rgeocache"}, args...))
	return out.String(), errOut.String(), err
}

func TestPlanTilesCommand(t *testing.T) {
	root := orb.Bound{Min: orb.Point{-10, -5}, Max: orb.Point{10, 5}}
	srv := planTestServer(t, root)

	// Run in an empty directory: planning must not create a spool or a cache.
	t.Chdir(t.TempDir())

	t.Run("defaults", func(t *testing.T) {
		stdout, _, err := runApp(t, "generate", "--plan-tiles",
			"--postpass-bbox", "-10,-5,10,5", "--postpass-url", srv.URL)
		if err != nil {
			t.Fatalf("generate --plan-tiles: %v", err)
		}
		var doc tilePlan
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Fatalf("stdout is not pure JSON: %v\n%s", err, stdout)
		}
		if len(doc.Tiles) != 1 {
			t.Fatalf("got %d tiles, want 1 with the default budget: %s", len(doc.Tiles), stdout)
		}
		if got := doc.Tiles[0].Counts.AddressNodes; got != 100 {
			t.Errorf("address nodes = %d, want the root count 100", got)
		}
	})

	t.Run("split", func(t *testing.T) {
		stdout, _, err := runApp(t, "generate", "--plan-tiles",
			"--postpass-bbox", "-10,-5,10,5", "--postpass-url", srv.URL,
			"--plan-max-elements", "10", "--plan-max-depth", "8", "--plan-min-span", "0.001")
		if err != nil {
			t.Fatalf("generate --plan-tiles: %v", err)
		}
		var doc tilePlan
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Fatalf("stdout is not pure JSON: %v\n%s", err, stdout)
		}
		if len(doc.Tiles) != 4 {
			t.Fatalf("got %d tiles, want 4: %s", len(doc.Tiles), stdout)
		}
		want := [][4]float64{
			{-10, -5, 0, 0},
			{-10, 0, 0, 5},
			{0, -5, 10, 0},
			{0, 0, 10, 5},
		}
		for i, tile := range doc.Tiles {
			got := [4]float64{tile.MinLon, tile.MinLat, tile.MaxLon, tile.MaxLat}
			if got != want[i] {
				t.Errorf("tile %d bbox = %v, want %v", i, got, want[i])
			}
			if tile.Counts.AddressNodes != 2 {
				t.Errorf("tile %d address nodes = %d, want the quadrant count 2", i, tile.Counts.AddressNodes)
			}
		}
	})

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("planning created files: %v", entries)
	}
}

func TestPlanTilesCommandConflicts(t *testing.T) {
	t.Run("output", func(t *testing.T) {
		for _, flag := range []string{"--output-v2", "-o"} {
			args := []string{"generate", "--plan-tiles", flag, "out.rgc", "--input", "in.osm.pbf"}
			_, _, err := runApp(t, args...)
			if err == nil || !strings.Contains(err.Error(),
				"--plan-tiles cannot be combined with --output or --output-v2") {
				t.Fatalf("%s error = %v, want a mutual exclusion error", flag, err)
			}
		}
	})

	t.Run("missing source", func(t *testing.T) {
		_, _, err := runApp(t, "generate", "--plan-tiles")
		if err == nil || !strings.Contains(err.Error(),
			"either --input, --postpass-bbox or --overpass-bbox must be set") {
			t.Fatalf("err = %v, want the source selection error", err)
		}
	})

	t.Run("source conflict", func(t *testing.T) {
		_, _, err := runApp(t, "generate", "--plan-tiles",
			"--input", "in.osm.pbf", "--postpass-bbox", "-10,-5,10,5")
		if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("err = %v, want the input/postpass conflict", err)
		}
	})

	t.Run("invalid options", func(t *testing.T) {
		for name, args := range map[string][]string{
			"max elements": {"--plan-max-elements", "0"},
			"min span":     {"--plan-min-span", "-1"},
		} {
			t.Run(name, func(t *testing.T) {
				full := append([]string{"generate", "--plan-tiles",
					"--postpass-bbox", "-10,-5,10,5"}, args...)
				_, _, err := runApp(t, full...)
				if err == nil || !strings.Contains(err.Error(), "tile options") {
					t.Fatalf("err = %v, want a tile options error", err)
				}
			})
		}
	})
}
