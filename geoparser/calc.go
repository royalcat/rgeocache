package geoparser

import (
	"github.com/paulmach/orb"
)

func (f *GeoGen) calcPlace(point orb.Point) string {
	out, _ := f.placeIndex.QueryPoint(point)
	return out
}

func (f *GeoGen) calcRegion(point orb.Point) string {
	out, _ := f.regionIndex.QueryPoint(point)
	return out
}
