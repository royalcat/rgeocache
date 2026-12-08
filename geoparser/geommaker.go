package geoparser

import (
	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
)

// makeLineString resolves the coordinates of a way's nodes into a line string,
// skipping the nodes that cannot be placed.
func (f *GeoGen) makeLineString(nodes osm.WayNodes) orb.LineString {
	scratch := getNodeScratch()
	defer putNodeScratch(scratch)

	ls := make(orb.LineString, 0, len(nodes))
	for _, n := range f.resolveNodes(nodes, scratch) {
		if n.ok {
			ls = append(ls, orb.Point{n.lon, n.lat})
		}
	}
	return ls
}
