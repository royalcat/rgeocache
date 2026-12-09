package main

import (
	"strings"
	"testing"
	"time"

	"github.com/paulmach/orb"
)

func overpassOpts() sourceOptions {
	return sourceOptions{
		OverpassBBoxSet:        true,
		OverpassBBox:           " -0.1278,51.5074,-0.1200,51.5120 ",
		OverpassURL:            "https://example.test/api/",
		OverpassTimeout:        2 * time.Minute,
		OverpassQueryTimeout:   60 * time.Second,
		OverpassMaxSize:        64 << 20,
		OverpassMaxRetries:     1,
		OverpassZoneSampleGrid: 1,
		OverpassZoneMargin:     0.5,
		Locale:                 "ru",
	}
}

func TestSelectSourceOverpass(t *testing.T) {
	opt := overpassOpts()
	plan, err := selectSource(opt)
	if err != nil {
		t.Fatalf("selectSource: %v", err)
	}
	if len(plan.Inputs) != 0 {
		t.Fatalf("inputs = %v, want none", plan.Inputs)
	}
	if plan.Postpass != nil {
		t.Fatal("Postpass is set for an Overpass source")
	}
	cfg := plan.Overpass
	if cfg == nil {
		t.Fatal("Overpass is nil")
	}
	if cfg.URL != opt.OverpassURL ||
		cfg.Timeout != opt.OverpassTimeout ||
		cfg.QueryTimeout != opt.OverpassQueryTimeout ||
		cfg.MaxSize != opt.OverpassMaxSize ||
		cfg.MaxRetries != opt.OverpassMaxRetries ||
		cfg.ZoneSampleGrid != opt.OverpassZoneSampleGrid ||
		cfg.ZoneMarginDegrees != opt.OverpassZoneMargin ||
		cfg.Locale != opt.Locale {
		t.Fatalf("config = %+v", *cfg)
	}
	want := orb.Bound{Min: orb.Point{-0.1278, 51.5074}, Max: orb.Point{-0.12, 51.512}}
	if cfg.BBox != want {
		t.Fatalf("bbox = %v, want %v", cfg.BBox, want)
	}
}

func TestSelectSourceOverpassEmptyLocale(t *testing.T) {
	opt := overpassOpts()
	opt.Locale = ""
	plan, err := selectSource(opt)
	if err != nil {
		t.Fatalf("selectSource: %v", err)
	}
	if plan.Overpass.Locale != "" {
		t.Fatalf("locale = %q, want empty", plan.Overpass.Locale)
	}
}

func TestSelectSourceOverpassErrors(t *testing.T) {
	t.Run("missing url", func(t *testing.T) {
		opt := overpassOpts()
		opt.OverpassURL = ""
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "--overpass-url") ||
			!strings.Contains(err.Error(), "--overpass-bbox") {
			t.Fatalf("err = %v, want an overpass-url requires overpass-bbox error", err)
		}
	})

	t.Run("input conflict", func(t *testing.T) {
		opt := overpassOpts()
		opt.Inputs = []string{"a.osm.pbf"}
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "--overpass-bbox") ||
			!strings.Contains(err.Error(), "--input") ||
			!strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("err = %v, want an overpass/input conflict error", err)
		}
	})

	t.Run("postpass conflict", func(t *testing.T) {
		opt := overpassOpts()
		opt.PostpassBBoxSet = true
		opt.PostpassBBox = "1,2,3,4"
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "--overpass-bbox") ||
			!strings.Contains(err.Error(), "--postpass-bbox") ||
			!strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("err = %v, want an overpass/postpass conflict error", err)
		}
	})

	t.Run("postpass flag with overpass bbox", func(t *testing.T) {
		opt := overpassOpts()
		opt.PostpassFlags = []string{"postpass-url"}
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "--postpass-url") ||
			!strings.Contains(err.Error(), "--postpass-bbox") {
			t.Fatalf("err = %v, want a postpass flag requires postpass-bbox error", err)
		}
	})

	t.Run("overpass flag without bbox", func(t *testing.T) {
		for _, name := range []string{
			"overpass-url",
			"overpass-timeout",
			"overpass-query-timeout",
			"overpass-maxsize",
			"overpass-max-retries",
			"overpass-zone-sample-grid",
			"overpass-zone-margin",
		} {
			t.Run(name, func(t *testing.T) {
				opt := sourceOptions{Inputs: []string{"a.osm.pbf"}, OverpassFlags: []string{name}}
				_, err := selectSource(opt)
				if err == nil || !strings.Contains(err.Error(), "--"+name) ||
					!strings.Contains(err.Error(), "--overpass-bbox") {
					t.Fatalf("err = %v, want a %s requires --overpass-bbox error", err, name)
				}
			})
		}
	})

	t.Run("malformed bbox", func(t *testing.T) {
		opt := overpassOpts()
		opt.OverpassBBox = "1,2,3"
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "--overpass-bbox") {
			t.Fatalf("err = %v, want a bbox error", err)
		}
	})
}
