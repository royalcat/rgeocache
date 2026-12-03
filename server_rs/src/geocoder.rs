//! Disk-backed reverse geocoder.
//!
//! Uses the mmap'd KD-tree spatial index for radius search, resolves string
//! IDs lazily from the string data block, and falls back to border trees
//! for region/country when a point is not found or is missing those fields.
use std::cmp::Ordering;
use std::collections::BinaryHeap;
use std::sync::Arc;

use crate::border_tree::BorderTree;
use crate::cache::{CacheFile, V2PointData};
use crate::forward_geocoder::{GeoObjectKind, GeocodeKindFilter};
use multiversion::multiversion;
use smallvec::SmallVec;

/// JSON-serializable reverse geocode result.
#[derive(serde::Serialize, Clone, Debug)]
pub struct Info {
    pub name: String,
    pub street: String,
    pub house_number: String,
    pub city: String,
    pub region: String,
    pub country: String,
    pub weight: u8,
}

/// One cached point returned by [`Geocoder::points_in_radius`].
#[derive(Debug, Clone)]
pub struct PointInRadius {
    /// Longitude in degrees.
    pub lon: f64,
    /// Latitude in degrees.
    pub lat: f64,
    /// The point's address; `region` and `country` are filled from the border
    /// trees when the stored record left them empty, like [`Geocoder::find`].
    pub info: Info,
    /// Object kind, from the cache's explicit type byte with a weight fallback.
    pub kind: GeoObjectKind,
}

/// Nearest points within a radius, with the total number of matches.
#[derive(Debug, Default)]
pub struct PointsInRadius {
    /// Up to the requested limit, nearest first.
    pub points: Vec<PointInRadius>,
    /// Total number of matching points; exceeds `points.len()` when truncated.
    pub total: usize,
}

/// Disk-backed reverse geocoder.
pub struct Geocoder {
    pub cache: Arc<CacheFile>,
    regions: BorderTree,
    countries: BorderTree,
    search_radius: f64,
}

impl Geocoder {
    /// Load a v2 cache file and build border trees.
    pub fn load(
        cache: Arc<CacheFile>,
        search_radius: f64,
    ) -> Result<Self, Box<dyn std::error::Error>> {
        let regions = BorderTree::build(&cache.zones, crate::cache::ZoneType::Region, true);
        let countries = BorderTree::build(&cache.zones, crate::cache::ZoneType::Country, false);

        log::info!(
            "Loaded v2 cache: {} points, {} zones, node_size={}",
            cache.num_points,
            cache.zones.len(),
            cache.node_size
        );

        Ok(Self {
            cache,
            regions,
            countries,
            search_radius,
        })
    }

    /// Find the closest address for the given coordinates.
    /// Returns `None` if nothing is found within the search radius.
    pub fn find(&self, lat: f64, lon: f64) -> Option<Info> {
        self.find_in_radius(lat, lon, self.search_radius)
    }

    /// Country name containing the given point (x=lon, y=lat), if any.
    ///
    /// Used by the forward geocoder to attach a country to every indexed point;
    /// the reverse path performs the same lookup inside [`Self::find_in_radius`].
    pub fn country_at(&self, lon: f64, lat: f64) -> Option<&str> {
        self.countries.query_point(lon, lat)
    }

    /// Find the closest address within the given radius (degrees).
    pub fn find_in_radius(&self, lat: f64, lon: f64, radius: f64) -> Option<Info> {
        if self.cache.num_points == 0 {
            return self.border_fallback(lat, lon);
        }

        let cache = &self.cache;

        let best_point = tree_find_in_radius(cache, lon, lat, radius);

        // --- Resolve the best match ---
        if let Some(data) = best_point {
            let mut info = resolve(cache, data);

            // Fallback region/country if point didn't have them
            let pt_x = lon;
            let pt_y = lat;
            if info.region.is_empty() {
                if let Some(region) = self.regions.query_point(pt_x, pt_y) {
                    info.region = region.to_string();
                }
            }
            if info.country.is_empty() {
                if let Some(country) = self.countries.query_point(pt_x, pt_y) {
                    info.country = country.to_string();
                }
            }

            return Some(info);
        }

        // --- No point within radius: try borders alone ---
        self.border_fallback(lat, lon)
    }

    /// Return up to `limit` cached points within `radius` degrees of (lat, lon),
    /// nearest first, along with the total number of matches.
    ///
    /// The kind filter selects object kinds; a cached point is never `zone`, so
    /// a zones-only filter matches nothing.
    pub fn points_in_radius(
        &self,
        lat: f64,
        lon: f64,
        radius: f64,
        limit: usize,
        filter: &GeocodeKindFilter,
    ) -> PointsInRadius {
        if self.cache.num_points == 0 {
            return PointsInRadius::default();
        }

        let mut collector = NearestCollector::new(limit);
        for_each_in_radius(&self.cache, lon, lat, radius, |x, y, data| {
            let kind = GeoObjectKind::from_cache(data.geo_type, data.weight);
            if !filter.matches(kind) {
                return;
            }
            collector.add(x, y, sq_dist(x, y, lon, lat), kind, data);
        });

        let mut points = Vec::with_capacity(collector.len());
        let total = collector.total;
        for hit in collector.into_sorted() {
            let mut info = resolve(&self.cache, hit.data);
            if info.region.is_empty() {
                if let Some(region) = self.regions.query_point(hit.lon, hit.lat) {
                    info.region = region.to_string();
                }
            }
            if info.country.is_empty() {
                if let Some(country) = self.countries.query_point(hit.lon, hit.lat) {
                    info.country = country.to_string();
                }
            }
            points.push(PointInRadius {
                lon: hit.lon,
                lat: hit.lat,
                info,
                kind: hit.kind,
            });
        }

        PointsInRadius { points, total }
    }

    /// Fallback: region/country from border trees only (no point match).
    fn border_fallback(&self, lat: f64, lon: f64) -> Option<Info> {
        let country = self.countries.query_point(lon, lat).map(|s| s.to_string());
        let region = self.regions.query_point(lon, lat).map(|s| s.to_string());

        if country.is_some() || region.is_some() {
            Some(Info {
                name: String::new(),
                street: String::new(),
                house_number: String::new(),
                city: String::new(),
                region: region.unwrap_or_default(),
                country: country.unwrap_or_default(),
                weight: 0,
            })
        } else {
            None
        }
    }
}

/// Visit every cache point within `radius` degrees of (lon, lat) — `x` is
/// longitude, `y` is latitude. This is the stack-based KD-tree traversal
/// (ported from kdbush_disk.go) that the reverse lookup and the points listing
/// share.
fn for_each_in_radius(
    cache: &CacheFile,
    lon: f64,
    lat: f64,
    radius: f64,
    mut visit: impl FnMut(f64, f64, V2PointData),
) {
    let r2 = radius * radius;

    // Stack-based KD-tree traversal (ported from kdbush_disk.go)
    let mut stack: SmallVec<(i64, i64, u8), 64> = SmallVec::with_capacity(64);
    stack.push((0, cache.num_points as i64 - 1, 0));

    while let Some((left, right, axis)) = stack.pop() {
        if left > right {
            continue;
        }

        let left_u = left as usize;
        let right_u = right as usize;

        // Leaf node: linear scan
        if right_u - left_u <= cache.node_size {
            let (idxs, coords) = cache.read_leaf(left_u, right_u);
            for i in 0..idxs.len() {
                let x = coords[i * 2].get();
                let y = coords[i * 2 + 1].get();
                if sq_dist(x, y, lon, lat) <= r2 {
                    visit(x, y, cache.read_point_data(idxs[i].get() as usize));
                }
            }
            continue;
        }

        // Internal node
        let m = ((left + right) as f64 / 2.0).floor() as usize;
        let (x, y) = cache.read_coord(m);
        let (x, y) = (x.get(), y.get());

        if sq_dist(x, y, lon, lat) <= r2 {
            let idx = cache.read_idx(m).get() as usize;
            visit(x, y, cache.read_point_data(idx));
        }

        let next_axis = (axis + 1) % 2;

        // Decide which children to visit
        let cmp = if axis == 0 {
            lon - radius
        } else {
            lat - radius
        };
        let coord_val = if axis == 0 { x } else { y };

        if cmp <= coord_val {
            stack.push((left, m as i64 - 1, next_axis));
        }
        let cmp = if axis == 0 {
            lon + radius
        } else {
            lat + radius
        };
        if cmp >= coord_val {
            stack.push((m as i64 + 1, right, next_axis));
        }
    }
}

/// Radius in degrees within which a building always outranks a non-building
/// candidate, whatever the distance ÷ weight score says. CRUTCH: a coarse
/// degree-space radius (about 100 m north-south, narrowing with the latitude)
/// added so reverse geocoding prefers the building at an address point over
/// the street the point sits on; replace it with a proper relevance model
/// when one exists. See AGENTS.md.
const BUILDING_PRIORITY_RADIUS_DEGREES: f64 = 100.0 / 111_320.0;

/// Weight at and above which a point counts as a building for the priority
/// tier. The generator gives buildings weight 10 and every other kind less.
const BUILDING_MIN_WEIGHT: u8 = 10;

/// Largest weight the generator emits (buildings). [`tree_find_in_radius`]
/// uses it to bound the search radius of a tier-1 best: a candidate can only
/// beat a score of `s` when `dist² < s · MAX_POINT_WEIGHT²`.
///
/// The generator contract is weights 10 (buildings), 5 (roads) and 3/2
/// (areas). A foreign cache with a heavier non-building point could be pruned
/// incorrectly; keep this in sync with the generator if the weight set grows.
const MAX_POINT_WEIGHT: f64 = BUILDING_MIN_WEIGHT as f64;

/// Whether `dist2` is within `allowed2`, with a few ulps of slack.
///
/// The bound is a mathematical lower bound (a rectangle distance or a score
/// threshold), but rectangle corners, score scaling and the candidate's own
/// `sq_dist` round independently. Including a tiny relative slack guarantees a
/// candidate exactly on the bound is never dropped by rounding, which would
/// change a coordinate tie-break.
#[inline(always)]
fn within_allowed(dist2: f64, allowed2: f64) -> bool {
    dist2 <= allowed2 + allowed2.abs() * 8.0 * f64::EPSILON
}

/// Squared distance from (`px`, `py`) to the closest point of a closed
/// axis-aligned rectangle. Zero when the point is inside.
#[inline(always)]
fn rect_dist2(px: f64, py: f64, min_x: f64, max_x: f64, min_y: f64, max_y: f64) -> f64 {
    let dx = if px < min_x {
        min_x - px
    } else if px > max_x {
        px - max_x
    } else {
        0.0
    };
    let dy = if py < min_y {
        min_y - py
    } else if py > max_y {
        py - max_y
    } else {
        0.0
    };
    dx * dx + dy * dy
}

/// One pending KD-tree range during a pruned find traversal.
///
/// The rectangle is the conservative region covered by the range: it starts
/// as the query's search box and every descent clips it with the node's split
/// half-space. `rect_dist2` to it is a lower bound on the distance to any
/// point in the range, so a range whose lower bound is beyond the current
/// allowed radius can be skipped without reading a single point payload.
#[derive(Clone, Copy)]
struct FindFrame {
    left: usize,
    right: usize,
    axis: u8,
    min_x: f64,
    max_x: f64,
    min_y: f64,
    max_y: f64,
}

/// Squared radius a candidate must fall within to possibly improve a best
/// rank. `priority2` is [`BUILDING_PRIORITY_RADIUS_DEGREES`] squared.
///
/// A tier-0 (building) best can only be improved by another tier-0 candidate,
/// and every tier-0 candidate is inside the priority box, so the box is the
/// exact bound. A tier-1 best needs `dist² / weight² < score`, i.e.
/// `dist² < 100 · score` for the generator's maximum weight of 10; the full
/// priority box stays included because an unseen tier-0 building beats any
/// tier-1 candidate on tier.
#[inline]
fn allowed_radius2(best_rank: (u8, f64, f64, f64), radius2: f64, priority2: f64) -> f64 {
    if best_rank.0 == 0 {
        radius2.min(priority2)
    } else {
        radius2.min(priority2.max(best_rank.1 * MAX_POINT_WEIGHT * MAX_POINT_WEIGHT))
    }
}

/// Rank one find candidate as `(tier, score, x, y)`. The primary key is the
/// tier: a building (weight >= [`BUILDING_MIN_WEIGHT`]) within
/// [`BUILDING_PRIORITY_RADIUS_DEGREES`] is tier 0 and wins over every tier-1
/// candidate. Within a tier the score orders: squared distance divided by the
/// squared weight — ranking by distance ÷ weight, so a heavier kind wins at a
/// proportionally larger distance — with exact score ties broken by longitude,
/// then latitude. The rank depends only on the candidate, so the winner does
/// not depend on the order the traversal visits points in.
fn point_rank(lon: f64, lat: f64, x: f64, y: f64, weight: u8) -> (u8, f64, f64, f64) {
    // A weight of 0 is not produced by the generator; treat it as the weakest
    // class so an unknown-weight point can still be found.
    let w = f64::from(weight.max(1));
    let dist2 = sq_dist(x, y, lon, lat);
    let tier = if weight >= BUILDING_MIN_WEIGHT
        && dist2 <= BUILDING_PRIORITY_RADIUS_DEGREES * BUILDING_PRIORITY_RADIUS_DEGREES
    {
        0
    } else {
        1
    };
    (tier, dist2 / (w * w), x, y)
}

/// Nearest point within `radius` degrees of (lon, lat) under the
/// [`point_rank`] order.
///
/// Unlike [`for_each_in_radius`], this does not visit every point in the
/// radius. It carries a lower-bound rectangle for each pending KD-tree range
/// and shrinks the allowed squared radius as the best rank improves:
///
/// * a tier-0 (building) best can only be improved by another tier-0 point,
///   so only the priority box or a smaller radius is explored;
/// * a tier-1 best can only be improved by a point with a better score, which
///   bounds its distance by `100 · score` (the generator's max weight is 10);
/// * the whole priority box stays in the bound while the best is tier 1, so an
///   unseen building is never pruned.
///
/// Point payloads are read only for candidates inside the allowed radius, so a
/// dense city spends a handful of reads instead of walking every road shape
/// point in the search radius. Pruning is strictly conservative (`>` on the
/// lower bound), so ties keep their traversal-independent `point_rank` order.
fn tree_find_in_radius(cache: &CacheFile, lon: f64, lat: f64, radius: f64) -> Option<V2PointData> {
    if cache.num_points == 0 {
        return None;
    }

    let radius = radius.max(0.0);
    let radius2 = radius * radius;
    let priority2 = BUILDING_PRIORITY_RADIUS_DEGREES * BUILDING_PRIORITY_RADIUS_DEGREES;

    let mut best_point: Option<V2PointData> = None;
    let mut best_rank = (u8::MAX, f64::INFINITY, f64::NEG_INFINITY, f64::NEG_INFINITY);
    let mut allowed2 = radius2;

    let mut stack: SmallVec<FindFrame, 64> = SmallVec::new();
    stack.push(FindFrame {
        left: 0,
        right: cache.num_points - 1,
        axis: 0,
        min_x: lon - radius,
        max_x: lon + radius,
        min_y: lat - radius,
        max_y: lat + radius,
    });

    while let Some(frame) = stack.pop() {
        if frame.left > frame.right {
            continue;
        }
        if frame.min_x > frame.max_x || frame.min_y > frame.max_y {
            continue;
        }
        if !within_allowed(
            rect_dist2(lon, lat, frame.min_x, frame.max_x, frame.min_y, frame.max_y),
            allowed2,
        ) {
            continue;
        }

        let left = frame.left;
        let right = frame.right;

        // Leaf node: scan the borrowed coordinate/index slices directly.
        if right - left <= cache.node_size {
            let (idxs, coords) = cache.read_leaf(left, right);
            for i in 0..idxs.len() {
                let x = coords[i * 2].get();
                let y = coords[i * 2 + 1].get();
                let dist2 = sq_dist(x, y, lon, lat);
                if !within_allowed(dist2, allowed2) {
                    continue;
                }
                let data = cache.read_point_data(idxs[i].get() as usize);
                let rank = point_rank(lon, lat, x, y, data.weight);
                if rank < best_rank {
                    best_rank = rank;
                    best_point = Some(data);
                    allowed2 = allowed_radius2(best_rank, radius2, priority2);
                }
            }
            continue;
        }

        // Internal node: its own point sits between the two children.
        let m = left + (right - left) / 2;
        let (split_x, split_y) = cache.read_coord(m);
        let (split_x, split_y) = (split_x.get(), split_y.get());
        if within_allowed(sq_dist(split_x, split_y, lon, lat), allowed2) {
            let data = cache.read_point_data(cache.read_idx(m).get() as usize);
            let rank = point_rank(lon, lat, split_x, split_y, data.weight);
            if rank < best_rank {
                best_rank = rank;
                best_point = Some(data);
                allowed2 = allowed_radius2(best_rank, radius2, priority2);
            }
        }

        let next_axis = (frame.axis + 1) % 2;
        let mut left_frame = frame;
        if m > left {
            left_frame.right = m - 1;
        } else {
            // Empty child range (only possible with a pathological node size).
            left_frame.left = 1;
            left_frame.right = 0;
        }
        left_frame.axis = next_axis;
        let mut right_frame = frame;
        if m < right {
            right_frame.left = m + 1;
        } else {
            right_frame.left = 1;
            right_frame.right = 0;
        }
        right_frame.axis = next_axis;
        if frame.axis == 0 {
            left_frame.max_x = left_frame.max_x.min(split_x);
            right_frame.min_x = right_frame.min_x.max(split_x);
        } else {
            left_frame.max_y = left_frame.max_y.min(split_y);
            right_frame.min_y = right_frame.min_y.max(split_y);
        }

        // Visit the child on the query's side of the split first: it is the
        // one most likely to hold a good candidate and shrink the bound early.
        let left_is_near = if frame.axis == 0 {
            lon <= split_x
        } else {
            lat <= split_y
        };
        let (near, far) = if left_is_near {
            (left_frame, right_frame)
        } else {
            (right_frame, left_frame)
        };

        // Push far first so the near child is popped (and searched) first.
        push_frame_if_relevant(&mut stack, far, lon, lat, allowed2);
        push_frame_if_relevant(&mut stack, near, lon, lat, allowed2);
    }

    best_point
}

/// Push a child range unless it is empty or already outside the allowed radius.
#[inline]
fn push_frame_if_relevant(
    stack: &mut SmallVec<FindFrame, 64>,
    frame: FindFrame,
    lon: f64,
    lat: f64,
    allowed2: f64,
) {
    if frame.left > frame.right || frame.min_x > frame.max_x || frame.min_y > frame.max_y {
        return;
    }
    if !within_allowed(
        rect_dist2(lon, lat, frame.min_x, frame.max_x, frame.min_y, frame.max_y),
        allowed2,
    ) {
        return;
    }
    stack.push(frame);
}

/// Keeps the nearest `limit` hits seen during a radius traversal with bounded
/// memory, while counting every match so callers can detect truncation.
struct NearestCollector {
    limit: usize,
    total: usize,
    /// Max-heap on distance²: the farthest kept hit is at the root.
    hits: BinaryHeap<NearestHit>,
}

struct NearestHit {
    dist2: f64,
    lon: f64,
    lat: f64,
    kind: GeoObjectKind,
    data: V2PointData,
}

impl PartialEq for NearestHit {
    fn eq(&self, other: &Self) -> bool {
        self.cmp(other) == Ordering::Equal
    }
}

impl Eq for NearestHit {}

impl PartialOrd for NearestHit {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

impl Ord for NearestHit {
    fn cmp(&self, other: &Self) -> Ordering {
        // BinaryHeap is a max-heap, so the worst kept hit must compare
        // greatest: farthest first, then larger longitude, then larger
        // latitude. The total order makes both what is dropped at the limit
        // and the returned order independent of traversal order.
        self.dist2
            .total_cmp(&other.dist2)
            .then_with(|| self.lon.total_cmp(&other.lon))
            .then_with(|| self.lat.total_cmp(&other.lat))
    }
}

impl NearestCollector {
    fn new(limit: usize) -> Self {
        Self {
            limit,
            total: 0,
            hits: BinaryHeap::new(),
        }
    }

    fn add(&mut self, lon: f64, lat: f64, dist2: f64, kind: GeoObjectKind, data: V2PointData) {
        self.total += 1;
        if self.limit == 0 {
            return;
        }

        let hit = NearestHit {
            dist2,
            lon,
            lat,
            kind,
            data,
        };
        if self.hits.len() < self.limit {
            self.hits.push(hit);
            return;
        }
        if let Some(worst) = self.hits.peek() {
            // `worst` is the least desirable kept hit; the heap must drop it
            // when the new hit ranks strictly better.
            if hit.cmp(worst) == Ordering::Less {
                self.hits.pop();
                self.hits.push(hit);
            }
        }
    }

    fn len(&self) -> usize {
        self.hits.len()
    }

    /// Drain the collector nearest-first.
    fn into_sorted(self) -> Vec<NearestHit> {
        let mut hits = self.hits.into_vec();
        hits.sort();
        hits
    }
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

/// Resolve string IDs from V2PointData using the cache's string table.
fn resolve(cache: &CacheFile, data: V2PointData) -> Info {
    Info {
        name: cache.read_string(data.name_id.get()),
        street: cache.read_string(data.street_id.get()),
        house_number: cache.read_string(data.house_number_id.get()),
        city: cache.read_string(data.city_id.get()),
        region: cache.read_string(data.region_id.get()),
        country: String::new(), // country only from border trees
        weight: data.weight,
    }
}

/// Squared distance between two points (x=lon, y=lat).
#[inline]
#[multiversion(targets = "simd")]
fn sq_dist(ax: f64, ay: f64, bx: f64, by: f64) -> f64 {
    let dx = ax - bx;
    let dy = ay - by;
    dx * dx + dy * dy
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_cache::{build_cache, open_cache, point_payload, TestZone};

    /// Cache with three points around the origin and one far away:
    ///
    /// - `(0.001, 0.001)` building, "Main 7", "Town"
    /// - `(-0.002, 0)`    road, "Ring Road"
    /// - `(0.006, 0)`     area
    /// - `(10, 10)`       building, far outside any test radius
    fn test_geocoder(search_radius: f64) -> Geocoder {
        // String ids: 0 = "", 1 = "Main", 2 = "7", 3 = "Town", 4 = "Ring Road"
        let strings = ["", "Main", "7", "Town", "Ring Road"];
        let points = [
            (0.001, 0.001, point_payload(0, 1, 2, 3, 0, 10, 1)),
            (-0.002, 0.0, point_payload(0, 4, 0, 0, 0, 5, 2)),
            (0.006, 0.0, point_payload(0, 0, 0, 0, 0, 3, 3)),
            (10.0, 10.0, point_payload(0, 0, 0, 0, 0, 10, 1)),
        ];
        let ring = vec![
            (-1.0, -1.0),
            (1.0, -1.0),
            (1.0, 1.0),
            (-1.0, 1.0),
            (-1.0, -1.0),
        ];
        let zones = [
            TestZone {
                zone_type: 1,
                name: "Test Region",
                ring: ring.clone(),
            },
            TestZone {
                zone_type: 2,
                name: "Testland",
                ring,
            },
        ];
        Geocoder::load(
            open_cache(&build_cache(&points, &strings, &zones)),
            search_radius,
        )
        .expect("load geocoder")
    }

    #[test]
    fn finds_points_nearest_first_with_border_fallback() {
        let geocoder = test_geocoder(0.01);
        let listed = geocoder.points_in_radius(0.0, 0.0, 0.01, 100, &GeocodeKindFilter::default());

        assert_eq!(listed.total, 3);
        assert_eq!(listed.points.len(), 3);

        let streets: Vec<&str> = listed
            .points
            .iter()
            .map(|point| point.info.street.as_str())
            .collect();
        assert_eq!(streets, ["Main", "Ring Road", ""], "nearest-first order");

        let nearest = &listed.points[0];
        assert_eq!(nearest.info.house_number, "7");
        assert_eq!(nearest.info.city, "Town");
        assert_eq!(nearest.info.region, "Test Region", "region border fallback");
        assert_eq!(nearest.info.country, "Testland", "country border fallback");
        assert_eq!(nearest.kind, GeoObjectKind::Building);
        assert!((nearest.lon - 0.001).abs() < f64::EPSILON);
        assert!((nearest.lat - 0.001).abs() < f64::EPSILON);

        let kinds: Vec<GeoObjectKind> = listed.points.iter().map(|point| point.kind).collect();
        assert_eq!(
            kinds,
            [
                GeoObjectKind::Building,
                GeoObjectKind::Road,
                GeoObjectKind::Area,
            ]
        );
    }

    #[test]
    fn limits_to_nearest_and_reports_total() {
        let geocoder = test_geocoder(0.01);
        let listed = geocoder.points_in_radius(0.0, 0.0, 0.01, 2, &GeocodeKindFilter::default());

        assert_eq!(listed.total, 3, "total counts every match");
        assert_eq!(listed.points.len(), 2, "limit caps the returned points");
        assert_eq!(listed.points[0].info.street, "Main");
        assert_eq!(listed.points[1].info.street, "Ring Road");
    }

    #[test]
    fn filters_by_kind() {
        let geocoder = test_geocoder(0.01);

        let roads =
            geocoder.points_in_radius(0.0, 0.0, 0.01, 100, &GeocodeKindFilter::from("road"));
        assert_eq!(roads.total, 1);
        assert_eq!(roads.points.len(), 1);
        assert_eq!(roads.points[0].info.street, "Ring Road");

        // A cache point is never a zone, so a zones-only filter matches nothing.
        let zones =
            geocoder.points_in_radius(0.0, 0.0, 0.01, 100, &GeocodeKindFilter::from("zone"));
        assert_eq!(zones.total, 0);
        assert!(zones.points.is_empty());
    }

    #[test]
    fn excludes_points_outside_the_radius() {
        let geocoder = test_geocoder(0.01);
        let listed =
            geocoder.points_in_radius(0.0, 0.0, 0.0015, 100, &GeocodeKindFilter::default());

        assert_eq!(listed.total, 1);
        assert_eq!(listed.points[0].info.street, "Main");
    }

    #[test]
    fn legacy_record_falls_back_to_weight_for_kind() {
        // A 21-byte record (no geo type byte) is widened with geo_type == 0,
        // so the kind must come from the weight.
        let strings = ["", "Ring Road"];
        let payload = {
            let mut payload = point_payload(0, 1, 0, 0, 0, 5, 0);
            payload.pop();
            payload
        };
        let geocoder = Geocoder::load(
            open_cache(&build_cache(&[(0.0, 0.0, payload)], &strings, &[])),
            0.01,
        )
        .expect("load geocoder");

        let listed = geocoder.points_in_radius(0.0, 0.0, 0.01, 10, &GeocodeKindFilter::default());
        assert_eq!(listed.total, 1);
        assert_eq!(listed.points[0].kind, GeoObjectKind::Road);
    }

    /// Cache with a road at `-0.002` and a building at `building_x`, both on
    /// the latitude of the origin.
    fn ranking_cache(building_x: f64) -> Geocoder {
        // String ids: 0 = "", 1 = "Building", 2 = "Road".
        let strings = ["", "Building", "Road"];
        let points = [
            (building_x, 0.0, point_payload(0, 1, 0, 0, 0, 10, 1)),
            (-0.002, 0.0, point_payload(0, 2, 0, 0, 0, 5, 2)),
        ];
        Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01)
            .expect("load geocoder")
    }

    #[test]
    fn find_ranks_by_distance_over_weight() {
        // Building at 0.003° vs road at 0.002°: the building is closer than
        // twice the road's distance, so its score (distance ÷ weight) wins.
        let found = ranking_cache(0.003).find(0.0, 0.0).expect("found");
        assert_eq!(found.street, "Building");

        // At 0.005° the building is beyond twice the road's distance and the
        // road wins.
        let found = ranking_cache(0.005).find(0.0, 0.0).expect("found");
        assert_eq!(found.street, "Road");
    }

    #[test]
    fn find_prefers_a_building_inside_the_priority_radius() {
        // String ids: 0 = "", 1 = "Building", 2 = "Road". The road at 0.0002°
        // scores better than the building at 0.0007° by distance ÷ weight
        // alone, but the building is inside the priority radius.
        let strings = ["", "Building", "Road"];
        let points = [
            (0.0007, 0.0, point_payload(0, 1, 0, 0, 0, 10, 1)),
            (0.0002, 0.0, point_payload(0, 2, 0, 0, 0, 5, 2)),
        ];
        let geocoder = Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01)
            .expect("load geocoder");
        assert_eq!(geocoder.find(0.0, 0.0).expect("found").street, "Building");

        // From 0.001° the building is outside the radius, so the road's better
        // score wins again.
        let points = [
            (0.001, 0.0, point_payload(0, 1, 0, 0, 0, 10, 1)),
            (0.0002, 0.0, point_payload(0, 2, 0, 0, 0, 5, 2)),
        ];
        let geocoder = Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01)
            .expect("load geocoder");
        assert_eq!(geocoder.find(0.0, 0.0).expect("found").street, "Road");
    }

    #[test]
    fn find_breaks_score_ties_by_coordinate() {
        // String ids: 0 = "", 1 = "East", 2 = "West".
        let strings = ["", "East", "West"];
        let points = [
            (0.003, 0.0, point_payload(0, 1, 0, 0, 0, 10, 1)),
            (-0.003, 0.0, point_payload(0, 2, 0, 0, 0, 10, 1)),
        ];
        let geocoder = Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01)
            .expect("load geocoder");

        let found = geocoder.find(0.0, 0.0).expect("found");
        assert_eq!(found.street, "West", "smaller longitude wins the tie");
    }

    #[test]
    fn find_is_independent_of_point_order() {
        // String ids: 0 = "", 1 = "Road", 2 = "Middle", 3 = "West".
        let strings = ["", "Road", "Middle", "West"];
        let forward = [
            (0.002, 0.0, point_payload(0, 1, 0, 0, 0, 5, 2)),
            (0.003, 0.001, point_payload(0, 2, 0, 0, 0, 10, 1)),
            (-0.003, 0.0, point_payload(0, 3, 0, 0, 0, 10, 1)),
        ];
        let reversed = [forward[2].clone(), forward[1].clone(), forward[0].clone()];

        let first = Geocoder::load(open_cache(&build_cache(&forward, &strings, &[])), 0.01)
            .expect("load forward cache");
        let second = Geocoder::load(open_cache(&build_cache(&reversed, &strings, &[])), 0.01)
            .expect("load reversed cache");

        for (lat, lon) in [(0.0, 0.0), (0.001, 0.001), (-0.002, 0.0), (0.002, 0.002)] {
            let a = first.find(lat, lon);
            let b = second.find(lat, lon);
            assert_eq!(
                a.map(|i| (i.street, i.house_number, i.weight)),
                b.map(|i| (i.street, i.house_number, i.weight)),
                "query ({lat}, {lon})"
            );
        }
    }

    // -----------------------------------------------------------------
    // Pruned-traversal differential tests
    // -----------------------------------------------------------------

    /// The pre-optimization full-radius traversal, kept as the oracle.
    fn tree_find_in_radius_reference(
        cache: &CacheFile,
        lon: f64,
        lat: f64,
        radius: f64,
    ) -> Option<V2PointData> {
        let mut best_point: Option<V2PointData> = None;
        let mut best_rank = (u8::MAX, f64::INFINITY, f64::NEG_INFINITY, f64::NEG_INFINITY);

        for_each_in_radius(cache, lon, lat, radius, |x, y, data| {
            let rank = point_rank(lon, lat, x, y, data.weight);
            if best_point.is_none() || rank < best_rank {
                best_rank = rank;
                best_point = Some(data);
            }
        });

        best_point
    }

    /// Brute force over every point, independent of the KD traversal.
    fn tree_find_in_radius_brute(
        points: &[(f64, f64, Vec<u8>)],
        lon: f64,
        lat: f64,
        radius: f64,
    ) -> Option<u32> {
        let r2 = radius * radius;
        let mut best: Option<((u8, f64, f64, f64), u32)> = None;
        for (x, y, payload) in points {
            if sq_dist(*x, *y, lon, lat) > r2 {
                continue;
            }
            let weight = payload[20];
            let rank = point_rank(lon, lat, *x, *y, weight);
            let name_id = u32::from_le_bytes(payload[0..4].try_into().unwrap());
            if best.is_none() || rank < best.unwrap().0 {
                best = Some((rank, name_id));
            }
        }
        best.map(|(_, id)| id)
    }

    /// `kdbush` layout, matching the Go writer: median split on alternating
    /// axes, leaves of at most 65 points.
    fn kd_sort(entries: &mut [(f64, f64, Vec<u8>)], left: usize, right: usize, axis: u8) {
        if right <= left || right - left <= 64 {
            return;
        }
        let m = left + (right - left) / 2;
        let offset = m - left;
        entries[left..=right].select_nth_unstable_by(offset, |a, b| {
            let (av, bv) = if axis == 0 { (a.0, b.0) } else { (a.1, b.1) };
            av.partial_cmp(&bv).expect("finite test coordinates")
        });
        kd_sort(entries, left, m - 1, (axis + 1) % 2);
        kd_sort(entries, m + 1, right, (axis + 1) % 2);
    }

    fn kd_cache(
        mut points: Vec<(f64, f64, Vec<u8>)>,
        radius: f64,
    ) -> (Geocoder, Vec<(f64, f64, Vec<u8>)>) {
        let last = points.len().saturating_sub(1);
        kd_sort(&mut points, 0, last, 0);
        let geocoder = Geocoder::load(open_cache(&build_cache(&points, &[""], &[])), radius)
            .expect("load kd cache");
        (geocoder, points)
    }

    fn ranked_name(cache: &CacheFile, lon: f64, lat: f64, radius: f64) -> Option<u32> {
        let reference = tree_find_in_radius_reference(cache, lon, lat, radius);
        let optimized = tree_find_in_radius(cache, lon, lat, radius);
        let name = |data: Option<V2PointData>| data.map(|d| d.name_id.get());
        // The test payloads carry a unique name id per point, so equality of
        // the selected id is equality of the selected point.
        assert_eq!(
            name(optimized),
            name(reference),
            "pruned traversal differs from reference at ({lon}, {lat}) radius {radius}"
        );
        name(optimized)
    }

    /// Deterministic xorshift so the differential test needs no `rand`.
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

    #[test]
    fn pruned_traversal_matches_reference_and_brute_force() {
        let mut rng = TestRng(0x9e37_79b9_7f4a_7c15);
        let mut points = Vec::new();
        // Dense cluster plus sparse outskirts, weights from the generator's set.
        let weights = [10u8, 10, 10, 5, 5, 3, 2];
        for next_id in (1u32..).take(400) {
            let (x, y) = if points.len() % 3 == 0 {
                ((rng.next_f64() - 0.5) * 0.10, (rng.next_f64() - 0.5) * 0.10)
            } else {
                ((rng.next_f64() - 0.5) * 0.02, (rng.next_f64() - 0.5) * 0.02)
            };
            let weight = weights[(rng.next_f64() * weights.len() as f64) as usize];
            points.push((x, y, point_payload(next_id, 0, 0, 0, 0, weight, 1)));
        }

        let (geocoder, sorted) = kd_cache(points, 0.01);
        let cache = &geocoder.cache;

        // Grid queries plus all point coordinates (vertices of the KD tree are
        // where a split-bound bug shows up first).
        let mut queries = Vec::new();
        for ix in -12..=12 {
            for iy in -12..=12 {
                queries.push((ix as f64 * 0.01, iy as f64 * 0.01));
            }
        }
        for (x, y, _) in sorted.iter().take(200) {
            queries.push((*x, *y));
        }

        for (lon, lat) in queries {
            for radius in [0.001, 0.01, 0.02] {
                let name = ranked_name(cache, lon, lat, radius);
                let brute = tree_find_in_radius_brute(&sorted, lon, lat, radius);
                assert_eq!(
                    name, brute,
                    "brute force differs at ({lon}, {lat}) radius {radius}"
                );
            }
        }
    }

    #[test]
    fn pruned_traversal_keeps_tier_zero_candidates_of_any_weight() {
        // A heavier building farther away can beat a nearer one on score, and
        // both are tier 0; the priority-box bound must keep the farther point.
        let mut points = vec![
            (0.0005, 0.0, point_payload(1, 0, 0, 0, 0, 10, 1)),
            (0.0008, 0.0, point_payload(2, 0, 0, 0, 0, 20, 1)),
            (0.0004, 0.0, point_payload(3, 0, 0, 0, 0, 5, 2)),
        ];
        // Name ids are only used for identification; sort keeps a valid tree.
        let last = points.len() - 1;
        kd_sort(&mut points, 0, last, 0);
        let cache = open_cache(&build_cache(&points, &[""], &[]));
        // The weight-20 building wins: 0.0008²/400 < 0.0005²/100.
        assert_eq!(
            ranked_name(&cache, 0.0, 0.0, 0.01),
            Some(2),
            "farther heavier tier-0 point must not be pruned"
        );
    }

    #[test]
    fn pruned_traversal_handles_priority_and_search_radius_boundaries() {
        let priority = BUILDING_PRIORITY_RADIUS_DEGREES;
        let mut points = vec![
            // Exactly on the priority boundary: still tier 0.
            (priority, 0.0, point_payload(1, 0, 0, 0, 0, 10, 1)),
            // Just outside the priority radius: tier 1.
            (priority * 1.01, 0.0, point_payload(2, 0, 0, 0, 0, 10, 1)),
            // A much closer road loses to the tier-0 boundary building.
            (priority / 10.0, 0.0, point_payload(3, 0, 0, 0, 0, 5, 2)),
        ];
        let last = points.len() - 1;
        kd_sort(&mut points, 0, last, 0);
        let cache = open_cache(&build_cache(&points, &[""], &[]));
        assert_eq!(ranked_name(&cache, 0.0, 0.0, 0.01), Some(1));

        // With a search radius below the priority radius, the boundary
        // building is outside the search and the road wins.
        let cache_small = open_cache(&build_cache(&points, &[""], &[]));
        assert_eq!(ranked_name(&cache_small, 0.0, 0.0, priority / 2.0), Some(3));
    }
}
