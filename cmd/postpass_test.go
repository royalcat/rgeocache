package main

import (
	"strings"
	"testing"
	"time"

	"github.com/paulmach/orb"
)

func TestParseBBox(t *testing.T) {
	tests := []struct {
		name    string
		flag    string
		text    string
		want    orb.Bound
		wantErr bool
	}{
		{
			name: "valid",
			flag: "postpass-bbox",
			text: "-0.1278,51.5074,-0.1200,51.5120",
			want: orb.Bound{Min: orb.Point{-0.1278, 51.5074}, Max: orb.Point{-0.12, 51.512}},
		},
		{
			name: "whitespace",
			flag: "overpass-bbox",
			text: " -1 , -2 , 3 , 4 ",
			want: orb.Bound{Min: orb.Point{-1, -2}, Max: orb.Point{3, 4}},
		},
		{name: "too few values", flag: "postpass-bbox", text: "1,2,3", wantErr: true},
		{name: "too many values", flag: "postpass-bbox", text: "1,2,3,4,5", wantErr: true},
		{name: "empty", flag: "postpass-bbox", text: "", wantErr: true},
		{name: "not a number", flag: "postpass-bbox", text: "a,2,3,4", wantErr: true},
		{name: "trailing comma", flag: "postpass-bbox", text: "1,2,3,", wantErr: true},
		{name: "NaN", flag: "postpass-bbox", text: "NaN,2,3,4", wantErr: true},
		{name: "+Inf", flag: "postpass-bbox", text: "1,2,+Inf,4", wantErr: true},
		{name: "-Inf", flag: "postpass-bbox", text: "1,-Inf,3,4", wantErr: true},
		{name: "inverted longitude", flag: "postpass-bbox", text: "4,2,3,4", wantErr: true},
		{name: "inverted latitude", flag: "postpass-bbox", text: "1,4,3,2", wantErr: true},
		{name: "equal bounds", flag: "postpass-bbox", text: "1,2,1,2", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseBBox(tc.flag, tc.text)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if !strings.Contains(err.Error(), "--"+tc.flag) {
					t.Errorf("error %q does not mention --%s", err, tc.flag)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("bound = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelectSource(t *testing.T) {
	validBBox := "1,2,3,4"
	postpassOpts := func() sourceOptions {
		return sourceOptions{
			PostpassBBoxSet:    true,
			PostpassBBox:       validBBox,
			PostpassURL:        "https://example.test/api",
			PostpassPageSize:   250,
			PostpassTimeout:    30 * time.Second,
			PostpassMaxRetries: 5,
			Locale:             "ru",
		}
	}

	t.Run("pbf inputs", func(t *testing.T) {
		plan, err := selectSource(sourceOptions{Inputs: []string{"a.osm.pbf", "b.osm.pbf"}})
		if err != nil {
			t.Fatalf("selectSource: %v", err)
		}
		if plan.Postpass != nil {
			t.Fatal("Postpass is set for a PBF input")
		}
		if len(plan.Inputs) != 2 || plan.Inputs[0] != "a.osm.pbf" {
			t.Fatalf("inputs = %v", plan.Inputs)
		}
		if plan.Locale != "" {
			t.Fatalf("locale = %q, want empty", plan.Locale)
		}
	})

	t.Run("pbf inputs with locale", func(t *testing.T) {
		plan, err := selectSource(sourceOptions{Inputs: []string{"a.osm.pbf"}, Locale: "ru"})
		if err != nil {
			t.Fatalf("selectSource: %v", err)
		}
		if plan.Locale != "ru" {
			t.Fatalf("locale = %q, want ru", plan.Locale)
		}
	})

	t.Run("postpass", func(t *testing.T) {
		opt := postpassOpts()
		plan, err := selectSource(opt)
		if err != nil {
			t.Fatalf("selectSource: %v", err)
		}
		if len(plan.Inputs) != 0 {
			t.Fatalf("inputs = %v, want none", plan.Inputs)
		}
		cfg := plan.Postpass
		if cfg == nil {
			t.Fatal("Postpass is nil")
		}
		if cfg.URL != opt.PostpassURL || cfg.PageSize != opt.PostpassPageSize ||
			cfg.Timeout != opt.PostpassTimeout || cfg.MaxRetries != opt.PostpassMaxRetries ||
			cfg.Locale != opt.Locale {
			t.Fatalf("config = %+v", *cfg)
		}
		if want := (orb.Bound{Min: orb.Point{1, 2}, Max: orb.Point{3, 4}}); cfg.BBox != want {
			t.Fatalf("bbox = %v, want %v", cfg.BBox, want)
		}
	})

	t.Run("postpass without locale", func(t *testing.T) {
		opt := postpassOpts()
		opt.Locale = ""
		plan, err := selectSource(opt)
		if err != nil {
			t.Fatalf("selectSource: %v", err)
		}
		if plan.Postpass.Locale != "" {
			t.Fatalf("locale = %q, want empty", plan.Postpass.Locale)
		}
	})

	t.Run("both sources", func(t *testing.T) {
		opt := postpassOpts()
		opt.Inputs = []string{"a.osm.pbf"}
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("err = %v, want a conflict error", err)
		}
	})

	t.Run("postpass flag without bbox", func(t *testing.T) {
		for _, name := range []string{"postpass-url", "postpass-page-size", "postpass-timeout", "postpass-max-retries"} {
			t.Run(name, func(t *testing.T) {
				opt := sourceOptions{Inputs: []string{"a.osm.pbf"}, PostpassFlags: []string{name}}
				_, err := selectSource(opt)
				if err == nil || !strings.Contains(err.Error(), "--"+name) ||
					!strings.Contains(err.Error(), "--postpass-bbox") {
					t.Fatalf("err = %v, want a %s requires --postpass-bbox error", err, name)
				}
			})
		}
	})

	t.Run("neither source", func(t *testing.T) {
		_, err := selectSource(sourceOptions{})
		if err == nil || !strings.Contains(err.Error(), "--postpass-bbox") ||
			!strings.Contains(err.Error(), "--input") {
			t.Fatalf("err = %v, want a missing input error", err)
		}
	})

	t.Run("malformed bbox", func(t *testing.T) {
		opt := postpassOpts()
		opt.PostpassBBox = "1,2,3"
		_, err := selectSource(opt)
		if err == nil || !strings.Contains(err.Error(), "--postpass-bbox") {
			t.Fatalf("err = %v, want a bbox error", err)
		}
	})
}
