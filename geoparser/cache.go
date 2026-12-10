package geoparser

import (
	"github.com/paulmach/orb/simplify"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/geomodel"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// localizationPair returns the official -> localized name translation carried
// by tags, if any.
func (f *GeoGen) localizationPair(tags osm.Tags) (official, localized string) {
	officialName := tags.Find(nameKey)
	localizedName := tags.Find(nameKey + ":" + f.config.PreferredLocalization)
	if officialName != "" && localizedName != "" && officialName != localizedName {
		return officialName, localizedName
	}
	return "", ""
}

// applyLocalization records a name translation carried by tags. It is called in
// source order from a single goroutine.
//
// When two objects translate the same official name differently, the first in
// source order wins, and the conflict is counted.
func (f *GeoGen) applyLocalization(tags osm.Tags) {
	official, localized := f.localizationPair(tags)
	if official == "" {
		return
	}
	if existing, loaded := f.localizationCache.LoadOrStore(official, localized); loaded && existing != localized {
		f.localizationConflicts++
	}
}

// cacheZone inserts one zone into its border tree and appends the region or
// country zone it produces. Places feed the place border tree only; regions
// feed the region border tree and produce a zone; countries produce a zone
// without a border tree, matching the original generator.
//
// The border trees get the full polygon. The output zone gets a simplified
// copy: DouglasPeucker rewrites the ring buffers in place, so simplifying the
// stored polygon would change the border index and the geometry a replaying
// source hands out.
func (f *GeoGen) cacheZone(zone osmrepo.Zone) {
	name := zone.Tags.Find(nameKey)
	if name == "" {
		return
	}

	usable := len(zone.Polygon) > 0 && !zone.Polygon.Bound().IsZero()
	if !usable {
		f.log.With("id", zone.ID).With("name", name).Warn("Zero bound place")
	}

	// Zone tags carried name translations into the localization cache in the
	// original relation pass, but only when the border polygon was usable.
	// Countries never did: their zone output is the only consumer of their
	// tags.
	if usable && zone.Kind != osmrepo.ZoneCountry {
		f.applyLocalization(zone.Tags)
	}

	switch zone.Kind {
	case osmrepo.ZonePlace:
		if usable {
			f.placeIndex.InsertBorderKeyed(name, name, zone.Polygon)
		}
	case osmrepo.ZoneRegion:
		if usable {
			f.regionIndex.InsertBorderKeyed(name, name, zone.Polygon)
		}
		f.appendOutputZone(&f.regions, zone)
	case osmrepo.ZoneCountry:
		f.appendOutputZone(&f.countries, zone)
	}
}

// appendOutputZone localizes a zone and appends its simplified polygon to dst.
func (f *GeoGen) appendOutputZone(dst *[]geomodel.Zone, zone osmrepo.Zone) {
	name := f.localizedName(zone.Tags)
	if name == "" {
		return
	}

	poly := simplify.DouglasPeucker(0.01).MultiPolygon(zone.Polygon.Clone())

	*dst = append(*dst, geomodel.Zone{
		Name:    name,
		Bounds:  poly.Bound(),
		Polygon: poly,
	})
}
