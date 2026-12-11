package geoparser

import (
	"unique"

	"github.com/paulmach/orb"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// emptyHandle is the interned empty string. Road and area points carry empty
// house numbers and streets; interning them once avoids a hash lookup per
// generated point.
var emptyHandle = unique.Make("")

// getHighwayName combines the way's ref and localized name exactly as the
// generator always has: a ref is prefixed to the name with one space.
func (f *GeoGen) getHighwayName(road *osmrepo.Road) string {
	highwayName := f.localizedName(road.Name)
	if road.Ref == "" {
		return highwayName
	}
	return road.Ref + " " + highwayName
}

// localizedName applies the tag-localized name first, then the translation
// cache, then the official name.
func (f *GeoGen) localizedName(names osmrepo.LocalizedNames) string {
	name := names.Official

	if f.config.PreferredLocalization != "" {
		if names.Localized != "" {
			return names.Localized
		}

		if localizedName, ok := f.localizationCache.Load(name); ok {
			return localizedName
		}
	}

	return name
}

// cityAddrFromTags resolves the city address that depends only on an object's
// names. A way or relation can compute it once instead of once per point; ok is
// false when the city has to be looked up from each point's location.
func (f *GeoGen) cityAddrFromTags(city osmrepo.LocalizedNames) (unique.Handle[string], bool) {
	name := city.Official

	if f.config.PreferredLocalization == "" {
		if name != "" {
			return unique.Make(name), true
		}
		return emptyHandle, false
	}

	if city.Localized != "" {
		return unique.Make(city.Localized), true
	}

	if localizedName, ok := f.localizationCache.Load(name); ok {
		return unique.Make(localizedName), true
	}

	return emptyHandle, false
}

func (f *GeoGen) localizedCityAddr(city osmrepo.LocalizedNames, point orb.Point) unique.Handle[string] {
	name := city.Official

	if f.config.PreferredLocalization == "" {
		if name != "" {
			return unique.Make(name)
		}
		return unique.Make(f.calcPlace(point))
	}

	if city.Localized != "" {
		return unique.Make(city.Localized)
	}

	if localizedName, ok := f.localizationCache.Load(name); ok {
		return unique.Make(localizedName)
	}

	if calcPlaceName := f.calcPlace(point); calcPlaceName != "" {
		if localizedName, ok := f.localizationCache.Load(calcPlaceName); ok {
			return unique.Make(localizedName)
		}

		return unique.Make(calcPlaceName)
	}

	return unique.Make(name)
}

// cityAt returns the city handle for a point in an object that already
// precomputed its tag-only city address.
func (f *GeoGen) cityAt(handle unique.Handle[string], fromTags bool, city osmrepo.LocalizedNames, point orb.Point) unique.Handle[string] {
	if fromTags {
		return handle
	}
	return f.localizedCityAddr(city, point)
}

func (f *GeoGen) localizedStreetName(street osmrepo.LocalizedNames) unique.Handle[string] {
	name := street.Official

	if f.config.PreferredLocalization == "" {
		return unique.Make(name)
	}

	if street.Localized != "" {
		return unique.Make(street.Localized)
	}

	if localizedName, ok := f.localizationCache.Load(name); ok {
		return unique.Make(localizedName)
	}

	return unique.Make(name)
}

func (f *GeoGen) localizedRegion(point orb.Point) unique.Handle[string] {

	if regionName := f.calcRegion(point); regionName != "" {
		if localizedName, ok := f.localizationCache.Load(regionName); ok {
			return unique.Make(localizedName)
		}

		return unique.Make(regionName)
	}

	return emptyHandle
}
