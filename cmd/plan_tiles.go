package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/urfave/cli/v3"
)

// planTiles implements generate --plan-tiles: it validates the same source
// flags as generation, builds the repository, prints the tile plan as JSON on
// stdout and closes the repository. It never opens an output cache or a spool.
func planTiles(_ context.Context, cmd *cli.Command) error {
	if cmd.IsSet("output") || cmd.IsSet("output-v2") {
		return fmt.Errorf("--plan-tiles cannot be combined with --output or --output-v2")
	}

	opts := osmrepo.TileOptions{
		MaxElements: cmd.Int64("plan-max-elements"),
		MaxDepth:    cmd.Int("plan-max-depth"),
		MinSpan:     cmd.Float64("plan-min-span"),
	}
	if _, err := opts.Normalize(); err != nil {
		return err
	}

	plan, err := selectSource(sourceOptionsFromCommand(cmd, preferredSourceLocale(cmd)))
	if err != nil {
		return err
	}

	repo, err := openSourceRepository(plan, cmd, nil)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	tiles, err := repo.PlanTiles(opts)
	if err != nil {
		return err
	}

	w := cmd.Root().Writer
	if w == nil {
		w = os.Stdout
	}
	return writeTilePlan(w, tiles)
}

// tilePlanJSON is the stable stdout document of --plan-tiles:
//
//	{"tiles":[{"min_lon":...,"min_lat":...,"max_lon":...,"max_lat":...,
//	           "counts":{"address_nodes":..., ...}}]}
//
// Every count field is always present, zero included, so a consumer sees a
// fixed schema. Translation relations are global and are only populated when
// the whole area is one tile (the root count); see PlanTiles.
type tilePlanJSON struct {
	Tiles []tilePlanTileJSON `json:"tiles"`
}

// tilePlanTileJSON is one tile: its bbox and the source counts inside it.
type tilePlanTileJSON struct {
	MinLon float64            `json:"min_lon"`
	MinLat float64            `json:"min_lat"`
	MaxLon float64            `json:"max_lon"`
	MaxLat float64            `json:"max_lat"`
	Counts tilePlanCountsJSON `json:"counts"`
}

// tilePlanCountsJSON mirrors osmrepo.Counts with lower_snake_case keys.
type tilePlanCountsJSON struct {
	AddressNodes         int64 `json:"address_nodes"`
	RoadWays             int64 `json:"road_ways"`
	BuildingWays         int64 `json:"building_ways"`
	ZoneRelations        int64 `json:"zone_relations"`
	BuildingRelations    int64 `json:"building_relations"`
	AreaRelations        int64 `json:"area_relations"`
	TranslationRelations int64 `json:"translation_relations"`
}

// writeTilePlan renders a plan as indented JSON with a trailing newline. It
// writes nothing else, so stdout stays machine-readable.
func writeTilePlan(w io.Writer, tiles []osmrepo.Tile) error {
	doc := tilePlanJSON{Tiles: make([]tilePlanTileJSON, 0, len(tiles))}
	for _, tile := range tiles {
		doc.Tiles = append(doc.Tiles, tilePlanTileJSON{
			MinLon: tile.BBox.Min.X(),
			MinLat: tile.BBox.Min.Y(),
			MaxLon: tile.BBox.Max.X(),
			MaxLat: tile.BBox.Max.Y(),
			Counts: tilePlanCountsJSON{
				AddressNodes:         tile.Counts.AddressNodes,
				RoadWays:             tile.Counts.RoadWays,
				BuildingWays:         tile.Counts.BuildingWays,
				ZoneRelations:        tile.Counts.ZoneRelations,
				BuildingRelations:    tile.Counts.BuildingRelations,
				AreaRelations:        tile.Counts.AreaRelations,
				TranslationRelations: tile.Counts.TranslationRelations,
			},
		})
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}
