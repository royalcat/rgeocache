package main

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo/overpass"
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

	// OverpassBBoxSet reports whether --overpass-bbox was given, and
	// OverpassBBox is its raw "minLon,minLat,maxLon,maxLat" value.
	OverpassBBoxSet bool
	OverpassBBox    string

	// OverpassFlags names the other Overpass-specific flags that were set, so
	// the validation can point at the one that needs --overpass-bbox.
	OverpassFlags []string

	// OverpassHeaders are the repeatable --overpass-header "key:value"
	// entries, parsed by selectSource into the Config's request headers.
	OverpassHeaders        []string
	OverpassURL            string
	OverpassTimeout        time.Duration
	OverpassQueryTimeout   time.Duration
	OverpassMaxSize        int64
	OverpassMaxRetries     int
	OverpassZoneSampleGrid int
	OverpassZoneMargin     float64

	// Locale is the generator's preferred localization with "official"
	// already mapped to the empty string. It is the PBF, Postpass and Overpass
	// locale too.
	Locale string
}

// sourcePlan is the validated choice of OSM input for generate. Exactly one of
// Inputs, Postpass and Overpass is selected. Locale is the mapped generator
// localization and applies to every source.
type sourcePlan struct {
	Inputs   []string
	Locale   string
	Postpass *postpass.Config
	Overpass *overpass.Config
}

// selectSource validates the input flags and decides which source generate
// reads from. It touches no files and no network.
func selectSource(opt sourceOptions) (sourcePlan, error) {
	// A flag that configures a remote source is meaningless without that
	// source's bbox, so point at the flag the user set.
	if !opt.PostpassBBoxSet && len(opt.PostpassFlags) > 0 {
		return sourcePlan{}, fmt.Errorf(
			"--%s requires --postpass-bbox",
			opt.PostpassFlags[0],
		)
	}
	if !opt.OverpassBBoxSet && len(opt.OverpassFlags) > 0 {
		return sourcePlan{}, fmt.Errorf(
			"--%s requires --overpass-bbox",
			opt.OverpassFlags[0],
		)
	}

	if opt.OverpassBBoxSet {
		if len(opt.Inputs) > 0 {
			return sourcePlan{}, fmt.Errorf("--overpass-bbox cannot be combined with --input")
		}
		if opt.PostpassBBoxSet {
			return sourcePlan{}, fmt.Errorf("--overpass-bbox cannot be combined with --postpass-bbox")
		}
		if opt.OverpassURL == "" {
			return sourcePlan{}, fmt.Errorf("--overpass-url is required with --overpass-bbox")
		}
		bbox, err := parseBBox("overpass-bbox", opt.OverpassBBox)
		if err != nil {
			return sourcePlan{}, err
		}
		headers, err := parseHeaders(opt.OverpassHeaders)
		if err != nil {
			return sourcePlan{}, err
		}
		return sourcePlan{Overpass: &overpass.Config{
			URL:               opt.OverpassURL,
			Headers:           headers,
			BBox:              bbox,
			Timeout:           opt.OverpassTimeout,
			QueryTimeout:      opt.OverpassQueryTimeout,
			MaxSize:           opt.OverpassMaxSize,
			MaxRetries:        opt.OverpassMaxRetries,
			ZoneSampleGrid:    opt.OverpassZoneSampleGrid,
			ZoneMarginDegrees: opt.OverpassZoneMargin,
			Locale:            opt.Locale,
		}, Locale: opt.Locale}, nil
	}

	if !opt.PostpassBBoxSet {
		if len(opt.Inputs) == 0 {
			return sourcePlan{}, fmt.Errorf(
				"either --input, --postpass-bbox or --overpass-bbox must be set",
			)
		}
		return sourcePlan{Inputs: opt.Inputs, Locale: opt.Locale}, nil
	}

	if len(opt.Inputs) > 0 {
		return sourcePlan{}, fmt.Errorf("--postpass-bbox cannot be combined with --input")
	}

	bbox, err := parseBBox("postpass-bbox", opt.PostpassBBox)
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
	}, Locale: opt.Locale}, nil
}

// parseBBox parses a "minLon,minLat,maxLon,maxLat" flag value into a bound.
// flag is the flag name used in error messages. All four values must be finite
// and the minimums must be less than the maximums.
func parseBBox(flag, text string) (orb.Bound, error) {
	parts := strings.Split(text, ",")
	if len(parts) != 4 {
		return orb.Bound{}, fmt.Errorf(
			"invalid --%s %q: want minLon,minLat,maxLon,maxLat", flag, text,
		)
	}

	var values [4]float64
	for i, part := range parts {
		value := strings.TrimSpace(part)
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return orb.Bound{}, fmt.Errorf(
				"invalid --%s %q: %q is not a number", flag, text, value,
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
				"invalid --%s %q: %s is not finite", flag, text, c.name,
			)
		}
	}
	if !(b.Min.X() < b.Max.X()) {
		return orb.Bound{}, fmt.Errorf(
			"invalid --%s %q: minLon %v must be less than maxLon %v",
			flag, text, b.Min.X(), b.Max.X(),
		)
	}
	if !(b.Min.Y() < b.Max.Y()) {
		return orb.Bound{}, fmt.Errorf(
			"invalid --%s %q: minLat %v must be less than maxLat %v",
			flag, text, b.Min.Y(), b.Max.Y(),
		)
	}
	return b, nil
}

// endpointHost renders an endpoint for logs without its path or query. Source
// URLs may embed API keys in the path, so logging the full URL would leak them.
func endpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<invalid>"
	}
	return u.Scheme + "://" + u.Host
}

// parseHeaders turns repeatable --overpass-header "key:value" values into the
// Overpass request headers. The name and value are trimmed of surrounding
// whitespace; an entry without a colon or with an empty name or value is
// rejected. A later entry for the same name replaces an earlier one.
func parseHeaders(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	headers := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, ":")
		if !ok {
			return nil, fmt.Errorf(
				"invalid --overpass-header %q: want key:value", entry,
			)
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" {
			return nil, fmt.Errorf(
				"invalid --overpass-header %q: header name is empty", entry,
			)
		}
		if value == "" {
			return nil, fmt.Errorf(
				"invalid --overpass-header %q: header value is empty", entry,
			)
		}
		headers[name] = value
	}
	return headers, nil
}
