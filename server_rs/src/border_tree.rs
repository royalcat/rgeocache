//! Border tree: spatial index for region/country polygon lookups.
//!
//! Uses an rstar R-tree for bounding-box filtering, then exact point-in-polygon
//! containment through an x-bucket ring index (a port of the Go generator's
//! `internal/bordertree`): every ring keeps its edges bucketed by longitude, so
//! a query tests only the edges whose longitude range covers the point instead
//! of walking a whole country boundary (Russia's mainland ring alone is ~5k
//! vertices). Small rings fall back to `geo`'s linear ring scan directly, so
//! their classification is bit-for-bit what the old implementation produced.
//!
//! The indexed scan is the same winding algorithm `geo` uses for
//! `MultiPolygon::contains`, with the coordinates transposed: `geo` casts a
//! horizontal ray to the right, which after transposing becomes a vertical ray
//! and makes "edge longitude range contains point longitude" the correct
//! candidate filter. Winding sign flips under the transpose, which does not
//! affect inside/outside, and boundary detection keeps `geo`'s exact
//! `value_in_between` rule.

use geo::algorithm::coordinate_position::{coord_pos_relative_to_ring, CoordPos};
use geo::algorithm::kernels::RobustKernel;
use geo::{Area, Coord, Kernel, LineString, Orientation};
use rstar::{PointDistance, RStarInsertionStrategy, RTree, RTreeObject, RTreeParams, AABB};

use crate::cache::ZoneType;

// ---------------------------------------------------------------------------
// Ring index
// ---------------------------------------------------------------------------

/// Target number of edges per longitude bucket.
const RING_BUCKET_TARGET: usize = 8;
/// Minimum number of buckets for a ring that gets an index.
const RING_BUCKET_MIN: usize = 16;
/// Maximum number of buckets for a ring that gets an index.
const RING_BUCKET_MAX: usize = 512;
/// Edges spanning more buckets than this are kept in a separate list that is
/// checked for every query, bounding both index size and per-query work.
const WIDE_BUCKET_LIMIT: usize = 16;
/// Rings shorter than this use `geo`'s linear scan; indexing them is not worth
/// the extra memory.
const RING_MIN_INDEX_LENGTH: usize = 24;

/// Bounding box of one ring in `(lon, lat)` degrees.
#[derive(Clone, Copy, Debug, Default)]
struct RingBBox {
    min_lon: f64,
    max_lon: f64,
    min_lat: f64,
    max_lat: f64,
}

impl RingBBox {
    fn from_line(line: &LineString<f64>) -> Self {
        let mut bbox = Self {
            min_lon: f64::INFINITY,
            max_lon: f64::NEG_INFINITY,
            min_lat: f64::INFINITY,
            max_lat: f64::NEG_INFINITY,
        };
        for point in &line.0 {
            bbox.min_lon = bbox.min_lon.min(point.x);
            bbox.max_lon = bbox.max_lon.max(point.x);
            bbox.min_lat = bbox.min_lat.min(point.y);
            bbox.max_lat = bbox.max_lat.max(point.y);
        }
        bbox
    }

    #[inline]
    fn contains(&self, lon: f64, lat: f64) -> bool {
        lon >= self.min_lon && lon <= self.max_lon && lat >= self.min_lat && lat <= self.max_lat
    }

    #[inline]
    fn is_finite(&self) -> bool {
        self.min_lon.is_finite()
            && self.max_lon.is_finite()
            && self.min_lat.is_finite()
            && self.max_lat.is_finite()
    }
}

/// One edge of a ring: `(a, b)` indexes into the ring's point array.
#[derive(Clone, Copy, Debug)]
struct EdgeRef {
    a: u32,
    b: u32,
}

/// Longitude-bucketed index over one ring's edges.
#[derive(Clone, Debug)]
struct RingIndex {
    min_lon: f64,
    inv_width: f64,
    n_buckets: usize,
    /// Bucket -> edge indexes whose longitude range covers the bucket.
    buckets: Vec<Vec<u32>>,
    /// Edges spanning more than [`WIDE_BUCKET_LIMIT`] buckets.
    wide: Vec<u32>,
    edges: Vec<EdgeRef>,
}

impl RingIndex {
    /// Build an index for `line`, or `None` when the ring is too small or
    /// degenerate (a single longitude) to benefit.
    fn build(line: &LineString<f64>, bbox: RingBBox) -> Option<Self> {
        let n = line.0.len();
        if n < RING_MIN_INDEX_LENGTH || !bbox.is_finite() {
            return None;
        }
        let width = bbox.max_lon - bbox.min_lon;
        if !width.is_finite() || width <= 0.0 {
            return None;
        }

        let n_buckets = (n / RING_BUCKET_TARGET).clamp(RING_BUCKET_MIN, RING_BUCKET_MAX);
        let mut index = Self {
            min_lon: bbox.min_lon,
            inv_width: 1.0 / width,
            n_buckets,
            buckets: vec![Vec::new(); n_buckets],
            wide: Vec::new(),
            edges: Vec::with_capacity(n),
        };

        // Match `geo::LineString::lines()`: consecutive pairs only. Zone rings
        // are closed, so the last point repeats the first and the closing edge
        // is (n-2, n-1).
        for i in 0..n - 1 {
            index.add_edge(line, i as u32, (i + 1) as u32);
        }

        Some(index)
    }

    #[inline]
    fn bucket(&self, lon: f64) -> usize {
        let bucket = ((lon - self.min_lon) * self.n_buckets as f64 * self.inv_width) as isize;
        bucket.clamp(0, self.n_buckets as isize - 1) as usize
    }

    fn add_edge(&mut self, line: &LineString<f64>, a: u32, b: u32) {
        let edge = EdgeRef { a, b };
        let edge_index = self.edges.len() as u32;
        self.edges.push(edge);

        let lon_a = line.0[a as usize].x;
        let lon_b = line.0[b as usize].x;
        let lo = lon_a.min(lon_b);
        let hi = lon_a.max(lon_b);
        let first = self.bucket(lo);
        let last = self.bucket(hi);
        if last - first > WIDE_BUCKET_LIMIT {
            self.wide.push(edge_index);
            return;
        }
        for bucket in self.buckets.iter_mut().take(last + 1).skip(first) {
            bucket.push(edge_index);
        }
    }
}

/// `geo`'s `value_in_between` (private upstream): inclusive range check with
/// either endpoint order.
#[inline]
fn value_in_between(value: f64, bound_1: f64, bound_2: f64) -> bool {
    if bound_1 < bound_2 {
        value >= bound_1 && value <= bound_2
    } else {
        value >= bound_2 && value <= bound_1
    }
}

/// One ring of a polygon, with its bounds and optional edge index.
#[derive(Clone, Debug)]
struct RingData {
    line: LineString<f64>,
    bbox: RingBBox,
    index: Option<RingIndex>,
}

impl RingData {
    fn new(line: LineString<f64>) -> Self {
        let bbox = RingBBox::from_line(&line);
        let index = RingIndex::build(&line, bbox);
        Self { line, bbox, index }
    }

    /// Position of `(lon, lat)` relative to this ring.
    ///
    /// Outside the ring's bbox is a cheap rejection. Indexed rings use the
    /// transposed winding scan; small rings go through `geo`'s linear function
    /// directly, preserving the old classification exactly.
    fn position(&self, lon: f64, lat: f64) -> CoordPos {
        if self.line.0.is_empty() || !self.bbox.contains(lon, lat) {
            return CoordPos::Outside;
        }
        match &self.index {
            Some(index) => self.indexed_position(index, lon, lat),
            None => coord_pos_relative_to_ring(Coord { x: lon, y: lat }, &self.line),
        }
    }

    fn indexed_position(&self, index: &RingIndex, lon: f64, lat: f64) -> CoordPos {
        // Transposed point: x = latitude, y = longitude. `geo`'s horizontal
        // ray in this space is the vertical ray in real coordinates.
        let point = Coord { x: lat, y: lon };
        let mut winding = 0i32;

        let check_edge = |edge_index: u32, winding: &mut i32| -> bool {
            let edge = index.edges[edge_index as usize];
            let start = self.line.0[edge.a as usize];
            let end = self.line.0[edge.b as usize];
            let start = Coord {
                x: start.y,
                y: start.x,
            };
            let end = Coord { x: end.y, y: end.x };

            // Same crossing rules as `geo::coord_pos_relative_to_ring`, with
            // transposed coordinates.
            if start.y <= point.y {
                if end.y >= point.y {
                    let orientation = RobustKernel::orient2d(start, end, point);
                    if orientation == Orientation::CounterClockwise && end.y != point.y {
                        *winding += 1;
                    } else if orientation == Orientation::Collinear
                        && value_in_between(point.x, start.x, end.x)
                    {
                        return true;
                    }
                }
            } else if end.y <= point.y {
                let orientation = RobustKernel::orient2d(start, end, point);
                if orientation == Orientation::Clockwise {
                    *winding -= 1;
                } else if orientation == Orientation::Collinear
                    && value_in_between(point.x, start.x, end.x)
                {
                    return true;
                }
            }
            false
        };

        for &edge in &index.wide {
            if check_edge(edge, &mut winding) {
                return CoordPos::OnBoundary;
            }
        }
        for &edge in &index.buckets[index.bucket(lon)] {
            if check_edge(edge, &mut winding) {
                return CoordPos::OnBoundary;
            }
        }

        if winding == 0 {
            CoordPos::Outside
        } else {
            CoordPos::Inside
        }
    }

    /// Linear `geo` classification, used as the differential-test oracle.
    #[cfg(test)]
    fn geo_position(&self, lon: f64, lat: f64) -> CoordPos {
        coord_pos_relative_to_ring(Coord { x: lon, y: lat }, &self.line)
    }
}

/// A polygon as indexed rings: ring 0 is the exterior, the rest are holes.
#[derive(Clone, Debug)]
struct IndexedPolygon {
    rings: Vec<RingData>,
}

impl IndexedPolygon {
    fn new(polygon: &geo::Polygon<f64>) -> Self {
        let mut rings = Vec::with_capacity(1 + polygon.interiors().len());
        rings.push(RingData::new(polygon.exterior().clone()));
        for hole in polygon.interiors() {
            rings.push(RingData::new(hole.clone()));
        }
        Self { rings }
    }

    /// Mirrors `geo`'s `Polygon::calculate_coordinate_position` for one
    /// polygon, including the hole short-circuit order.
    fn position(&self, lon: f64, lat: f64) -> CoordPos {
        let Some(exterior) = self.rings.first() else {
            return CoordPos::Outside;
        };
        match exterior.position(lon, lat) {
            CoordPos::Outside => CoordPos::Outside,
            CoordPos::OnBoundary => CoordPos::OnBoundary,
            CoordPos::Inside => {
                for hole in &self.rings[1..] {
                    match hole.position(lon, lat) {
                        CoordPos::Outside => {}
                        CoordPos::OnBoundary => return CoordPos::OnBoundary,
                        CoordPos::Inside => return CoordPos::Outside,
                    }
                }
                CoordPos::Inside
            }
        }
    }
}

/// A multipolygon as indexed polygons.
#[derive(Clone, Debug)]
struct IndexedMultiPolygon {
    polygons: Vec<IndexedPolygon>,
}

impl IndexedMultiPolygon {
    fn new(multipolygon: &geo::MultiPolygon<f64>) -> Self {
        Self {
            polygons: multipolygon.0.iter().map(IndexedPolygon::new).collect(),
        }
    }

    /// Mirrors `geo`'s `MultiPolygon::calculate_coordinate_position`: inside
    /// wins unless the point is on a boundary an odd number of times.
    fn position(&self, lon: f64, lat: f64) -> CoordPos {
        let mut inside = false;
        let mut boundary_count = 0usize;
        for polygon in &self.polygons {
            match polygon.position(lon, lat) {
                CoordPos::Outside => {}
                CoordPos::OnBoundary => boundary_count += 1,
                CoordPos::Inside => inside = true,
            }
        }
        if boundary_count % 2 == 1 {
            CoordPos::OnBoundary
        } else if inside {
            CoordPos::Inside
        } else {
            CoordPos::Outside
        }
    }

    #[inline]
    fn contains(&self, lon: f64, lat: f64) -> bool {
        self.position(lon, lat) == CoordPos::Inside
    }
}

// ---------------------------------------------------------------------------
// R-tree entry
// ---------------------------------------------------------------------------

#[derive(Clone, Debug)]
struct ZoneEntry {
    name: String,
    area: f64,
    envelope: AABB<[f64; 2]>,
    polygons: IndexedMultiPolygon,
}

impl RTreeObject for ZoneEntry {
    type Envelope = AABB<[f64; 2]>;

    #[inline]
    fn envelope(&self) -> Self::Envelope {
        self.envelope
    }
}

impl PointDistance for ZoneEntry {
    #[inline]
    fn distance_2(&self, point: &[f64; 2]) -> f64 {
        self.envelope.distance_2(point)
    }
}

// ---------------------------------------------------------------------------
// BorderTree
// ---------------------------------------------------------------------------

struct BorderRTreeNodeParameters;

impl RTreeParams for BorderRTreeNodeParameters {
    const MIN_SIZE: usize = 2;
    const MAX_SIZE: usize = 6;
    const REINSERTION_COUNT: usize = 3;
    type DefaultInsertionStrategy = RStarInsertionStrategy;
}

type BorderRTree = RTree<ZoneEntry, BorderRTreeNodeParameters>;

/// Spatial index for zone polygons (regions or countries).
pub struct BorderTree {
    tree: BorderRTree,
    smallest: bool,
}

impl BorderTree {
    /// Build a border tree from a set of zones of the given type.
    ///
    /// `smallest` selects the smallest containing polygon instead of the first
    /// match. Use it for regions and places, where overlapping boundaries
    /// (for example former provinces and current regions) must resolve
    /// deterministically; keep `false` for countries.
    pub fn build(
        zones: &[crate::cache::IndexedZone],
        filter_type: ZoneType,
        smallest: bool,
    ) -> Self {
        let entries: Vec<ZoneEntry> = zones
            .iter()
            .filter(|z| z.zone_type == filter_type)
            .map(|z| {
                let bbox = polygon_bbox(&z.polygon);
                ZoneEntry {
                    name: z.name.clone(),
                    area: z.polygon.unsigned_area(),
                    polygons: IndexedMultiPolygon::new(&z.polygon),
                    envelope: AABB::from_corners(
                        [bbox.min().x, bbox.min().y],
                        [bbox.max().x, bbox.max().y],
                    ),
                }
            })
            .collect();

        Self {
            tree: BorderRTree::bulk_load_with_params(entries),
            smallest,
        }
    }

    /// Query for the name of the polygon containing the given point.
    /// x = longitude, y = latitude.
    pub fn query_point(&self, x: f64, y: f64) -> Option<&str> {
        let point = [x, y];

        // Find all candidates whose bounding box contains the point.
        let mut best: Option<&ZoneEntry> = None;
        for entry in self.tree.locate_all_at_point(point) {
            if !entry.polygons.contains(x, y) {
                continue;
            }

            if !self.smallest {
                return Some(&entry.name);
            }

            best = match best {
                None => Some(entry),
                Some(current)
                    if entry.area < current.area
                        || (entry.area == current.area && entry.name < current.name) =>
                {
                    Some(entry)
                }
                Some(current) => Some(current),
            };
        }
        best.map(|entry| entry.name.as_str())
    }
}

/// Compute the bounding box of a MultiPolygon.
fn polygon_bbox(mp: &geo::MultiPolygon<f64>) -> geo::Rect<f64> {
    let mut bbox: Option<geo::Rect<f64>> = None;
    for poly in &mp.0 {
        for coord in poly.exterior().coords() {
            match &mut bbox {
                Some(b) => {
                    let mut min = b.min();
                    let mut max = b.max();
                    if coord.x < min.x {
                        min.x = coord.x;
                    }
                    if coord.y < min.y {
                        min.y = coord.y;
                    }
                    if coord.x > max.x {
                        max.x = coord.x;
                    }
                    if coord.y > max.y {
                        max.y = coord.y;
                    }
                    *b = geo::Rect::new(min, max);
                }
                None => {
                    bbox = Some(geo::Rect::new(*coord, *coord));
                }
            }
        }
    }
    bbox.unwrap_or_else(|| {
        geo::Rect::new(geo::Coord { x: 0.0, y: 0.0 }, geo::Coord { x: 0.0, y: 0.0 })
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::cache::{IndexedZone, ZoneType};
    use geo::{Contains, CoordinatePosition};

    fn square(min_x: f64, min_y: f64, max_x: f64, max_y: f64) -> geo::MultiPolygon<f64> {
        geo::MultiPolygon(vec![geo::Polygon::new(
            geo::LineString::from(vec![
                (min_x, min_y),
                (max_x, min_y),
                (max_x, max_y),
                (min_x, max_y),
                (min_x, min_y),
            ]),
            vec![],
        )])
    }

    fn zone(name: &str, min_x: f64, min_y: f64, max_x: f64, max_y: f64) -> IndexedZone {
        IndexedZone {
            name: name.to_string(),
            zone_type: ZoneType::Region,
            polygon: square(min_x, min_y, max_x, max_y),
            centroid: geo::Point::new(0.0, 0.0),
        }
    }

    #[test]
    fn smallest_region_is_insertion_order_independent() {
        let large = zone("province", 0.0, 0.0, 2.0, 2.0);
        let small = zone("region", 0.5, 0.5, 1.5, 1.5);

        for zones in [
            vec![large.clone(), small.clone()],
            vec![small.clone(), large.clone()],
        ] {
            let tree = BorderTree::build(&zones, ZoneType::Region, true);
            assert_eq!(tree.query_point(1.0, 1.0), Some("region"));
            assert_eq!(tree.query_point(0.25, 0.25), Some("province"));
        }
    }

    #[test]
    fn smallest_region_breaks_equal_area_ties_by_name() {
        let left = zone("a", 0.0, 0.0, 2.0, 1.0);
        let right = zone("b", 1.0, 0.0, 3.0, 1.0);

        for zones in [
            vec![left.clone(), right.clone()],
            vec![right.clone(), left.clone()],
        ] {
            let tree = BorderTree::build(&zones, ZoneType::Region, true);
            assert_eq!(tree.query_point(1.5, 0.5), Some("a"));
        }
    }

    #[test]
    fn first_match_is_kept_for_countries() {
        let mut country = zone("country", 0.0, 0.0, 2.0, 2.0);
        country.zone_type = ZoneType::Country;
        let zones = vec![country];
        let tree = BorderTree::build(&zones, ZoneType::Country, false);
        assert_eq!(tree.query_point(1.0, 1.0), Some("country"));
        assert_eq!(tree.query_point(3.0, 3.0), None);
    }

    /// Closed circle ring with `segments` edges (the last point repeats the
    /// first), the shape that exercises the indexed winding path.
    fn circle(cx: f64, cy: f64, radius: f64, segments: usize) -> geo::LineString<f64> {
        let mut coords = Vec::with_capacity(segments + 1);
        for i in 0..segments {
            let angle = std::f64::consts::TAU * i as f64 / segments as f64;
            coords.push(geo::Coord {
                x: cx + radius * angle.cos(),
                y: cy + radius * angle.sin(),
            });
        }
        // Close exactly: `sin(TAU)` is not exactly zero, and geo's ring scan
        // debug-asserts that the first and last coordinates are equal.
        coords.push(coords[0]);
        geo::LineString::new(coords)
    }

    /// Deterministic pseudo-random points for the differential grid.
    struct TestRng(u64);
    impl TestRng {
        fn next_f64(&mut self) -> f64 {
            let mut x = self.0;
            x ^= x >> 12;
            x ^= x << 25;
            x ^= x >> 27;
            self.0 = x;
            (x.wrapping_mul(0x2545_f491_4f6c_dd1d) >> 11) as f64 / (1u64 << 53) as f64
        }
    }

    fn assert_same_position(a: CoordPos, b: CoordPos, lon: f64, lat: f64) {
        assert_eq!(a, b, "position differs at ({lon}, {lat}): {a:?} vs {b:?}");
    }

    #[test]
    fn indexed_ring_matches_geo_on_a_large_ring() {
        let exterior = circle(10.0, 20.0, 3.0, 300);
        let hole = circle(10.5, 20.2, 0.7, 80);
        let polygon = geo::Polygon::new(exterior.clone(), vec![hole.clone()]);
        let multipolygon = geo::MultiPolygon(vec![polygon.clone()]);
        let indexed = IndexedMultiPolygon::new(&multipolygon);

        // The ring must actually take the indexed path.
        assert!(indexed.polygons[0].rings[0].index.is_some());
        assert!(indexed.polygons[0].rings[1].index.is_some());

        let check = |lon: f64, lat: f64| {
            assert_same_position(
                indexed.position(lon, lat),
                polygon.coordinate_position(&geo::Coord { x: lon, y: lat }),
                lon,
                lat,
            );
        };

        // Grid through the shapes: inside, outside, hole and boundaries.
        for ix in -40..=40 {
            for iy in -40..=40 {
                let lon = 10.0 + ix as f64 * 0.1;
                let lat = 20.0 + iy as f64 * 0.1;
                check(lon, lat);
            }
        }

        // Every vertex and edge midpoint of both rings, including the
        // degenerate endpoint cases the winding rules care about.
        for ring in [&exterior, &hole] {
            for (index, point) in ring.0.iter().enumerate() {
                check(point.x, point.y);
                let next = &ring.0[(index + 1) % ring.0.len()];
                check((point.x + next.x) * 0.5, (point.y + next.y) * 0.5);
            }
        }

        // Random points in and around the ring.
        let mut rng = TestRng(0x1234_5678_9abc_def0);
        for _ in 0..4000 {
            let lon = 10.0 + (rng.next_f64() - 0.5) * 8.0;
            let lat = 20.0 + (rng.next_f64() - 0.5) * 8.0;
            check(lon, lat);
        }

        // `MultiPolygon::contains` must agree with the old `geo` path.
        let mut hits = 0usize;
        for _ in 0..2000 {
            let lon = 10.0 + (rng.next_f64() - 0.5) * 8.0;
            let lat = 20.0 + (rng.next_f64() - 0.5) * 8.0;
            let expected = multipolygon.contains(&geo::Point::new(lon, lat));
            assert_eq!(
                indexed.contains(lon, lat),
                expected,
                "contains at ({lon}, {lat})"
            );
            hits += expected as usize;
        }
        assert!(hits > 0, "test must hit the polygon at least sometimes");
    }

    #[test]
    fn indexed_multipolygon_matches_geo_boundary_parity() {
        // Two overlapping polygons: a point inside one and on the boundary of
        // the other is `OnBoundary` in geo, not `Inside`.
        let left = geo::Polygon::new(circle(0.0, 0.0, 1.0, 120), vec![]);
        let right = geo::Polygon::new(circle(1.5, 0.0, 1.0, 120), vec![]);
        let multipolygon = geo::MultiPolygon(vec![left, right]);
        let indexed = IndexedMultiPolygon::new(&multipolygon);
        // A point on the right circle's boundary and inside the left circle.
        let lon = 0.5;
        let lat = 0.0;
        assert_same_position(
            indexed.position(lon, lat),
            multipolygon.coordinate_position(&geo::Coord { x: lon, y: lat }),
            lon,
            lat,
        );
        // Interior of each and outside both.
        for (lon, lat) in [(0.0, 0.0), (1.5, 0.0), (4.0, 0.0), (0.9, 0.0)] {
            assert_same_position(
                indexed.position(lon, lat),
                multipolygon.coordinate_position(&geo::Coord { x: lon, y: lat }),
                lon,
                lat,
            );
        }
    }

    /// Keep the linear `geo` classification for a ring next to the indexed one
    /// so failures point at the sweep rather than the fixture.
    #[test]
    fn indexed_ring_keeps_linear_oracle_in_sync() {
        let ring = circle(0.0, 0.0, 2.0, 200);
        let data = RingData::new(ring);
        assert!(data.index.is_some());
        let mut rng = TestRng(0xfeed_face_cafe_beef);
        for _ in 0..5000 {
            let lon = (rng.next_f64() - 0.5) * 5.0;
            let lat = (rng.next_f64() - 0.5) * 5.0;
            assert_same_position(
                data.position(lon, lat),
                data.geo_position(lon, lat),
                lon,
                lat,
            );
        }
    }
}
