package geoparser

import (
	"github.com/paulmach/orb/simplify"
	"github.com/royalcat/rgeocache/geomodel"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// applyTranslation records a name translation. It is called in source order
// from a single goroutine.
//
// When two objects translate the same official name differently, the first in
// source order wins, and the conflict is counted.
func (f *GeoGen) applyTranslation(translation osmrepo.NameTranslation) {
	if translation.Official == "" {
		return
	}
	if existing, loaded := f.localizationCache.LoadOrStore(translation.Official, translation.Localized); loaded && existing != translation.Localized {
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
	name := zone.Names.Official
	if name == "" {
		return
	}

	usable := len(zone.Polygon) > 0 && !zone.Polygon.Bound().IsZero()
	if !usable {
		f.log.With("id", zone.ID).With("name", name).Warn("Zero bound place")
	}

	// Zone names carry tag-localized names into the localization cache, but
	// only when the border polygon is usable. Countries never did: their zone
	// output is the only consumer of their names.
	if usable && zone.Kind != osmrepo.ZoneCountry &&
		zone.Names.Localized != "" && zone.Names.Localized != zone.Names.Official {
		f.applyTranslation(osmrepo.NameTranslation{
			Official:  zone.Names.Official,
			Localized: zone.Names.Localized,
		})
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
	name := f.localizedName(zone.Names)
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
