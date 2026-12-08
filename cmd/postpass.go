package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo/postpass"
)

// sourceOptions are the parsed generate flags that choose the OSM input.
type sourceOptions struct {
	// Inputs are the PBF files from -i/--input.
	Inputs []string

	// PostpassBBoxSet reports whether --postpass-bbox was given, and
	// PostpassBBox is its raw "minLon,minLat,maxLon,maxLat" value.
	PostpassBBoxSet bool
	PostpassBBox    string

	// PostpassFlags names the other Postpass-specific flags that were set, so
	// the validation can point at the one that needs --postpass-bbox.
	PostpassFlags []string

	PostpassURL        string
	PostpassPageSize   int
	PostpassTimeout    time.Duration
	PostpassMaxRetries int

	// Locale is the generator's preferred localization with "official"
	// already mapped to the empty string. It is the Postpass locale too.
	Locale string
}

// sourcePlan is the validated choice of OSM input for generate. Exactly one of
// Inputs and Postpass is non-empty.
type sourcePlan struct {
	Inputs   []string
	Postpass *postpass.Config
}

// selectSource validates the input flags and decides which source generate
// reads from. It touches no files and no network.
func selectSource(opt sourceOptions) (sourcePlan, error) {
	if !opt.PostpassBBoxSet {
		if len(opt.PostpassFlags) > 0 {
			return sourcePlan{}, fmt.Errorf(
				"--%s requires --postpass-bbox",
				opt.PostpassFlags[0],
			)
		}
		if len(opt.Inputs) == 0 {
			return sourcePlan{}, fmt.Errorf("either --input or --postpass-bbox must be set")
		}
		return sourcePlan{Inputs: opt.Inputs}, nil
	}

	if len(opt.Inputs) > 0 {
		return sourcePlan{}, fmt.Errorf("--postpass-bbox cannot be combined with --input")
	}

	bbox, err := parsePostpassBBox(opt.PostpassBBox)
	if err != nil {
		return sourcePlan{}, err
	}

	return sourcePlan{Postpass: &postpass.Config{
		URL:        opt.PostpassURL,
		BBox:       bbox,
		PageSize:   opt.PostpassPageSize,
		Timeout:    opt.PostpassTimeout,
		MaxRetries: opt.PostpassMaxRetries,
		Locale:     opt.Locale,
	}}, nil
}

// parsePostpassBBox parses "minLon,minLat,maxLon,maxLat" into a bound. All
// four values must be finite and the minimums must be less than the maximums.
func parsePostpassBBox(text string) (orb.Bound, error) {
	parts := strings.Split(text, ",")
	if len(parts) != 4 {
		return orb.Bound{}, fmt.Errorf(
			"invalid --postpass-bbox %q: want minLon,minLat,maxLon,maxLat", text,
		)
	}

	var values [4]float64
	for i, part := range parts {
		value := strings.TrimSpace(part)
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return orb.Bound{}, fmt.Errorf(
				"invalid --postpass-bbox %q: %q is not a number", text, value,
			)
		}
		values[i] = v
	}

	b := orb.Bound{
		Min: orb.Point{values[0], values[1]},
		Max: orb.Point{values[2], values[3]},
	}
	for _, c := range []struct {
		name  string
		value float64
	}{
		{"minLon", b.Min.X()},
		{"minLat", b.Min.Y()},
		{"maxLon", b.Max.X()},
		{"maxLat", b.Max.Y()},
	} {
		if math.IsNaN(c.value) || math.IsInf(c.value, 0) {
			return orb.Bound{}, fmt.Errorf(
				"invalid --postpass-bbox %q: %s is not finite", text, c.name,
			)
		}
	}
	if !(b.Min.X() < b.Max.X()) {
		return orb.Bound{}, fmt.Errorf(
			"invalid --postpass-bbox %q: minLon %v must be less than maxLon %v",
			text, b.Min.X(), b.Max.X(),
		)
	}
	if !(b.Min.Y() < b.Max.Y()) {
		return orb.Bound{}, fmt.Errorf(
			"invalid --postpass-bbox %q: minLat %v must be less than maxLat %v",
			text, b.Min.Y(), b.Max.Y(),
		)
	}
	return b, nil
}
