//! Criterion benchmarks for reverse geocoding.
//!
//! The benchmark is data-dependent: it needs a v2 cache file. Point
//! `RGEOCACHE_BENCH_CACHE` at one, or leave it unset to use the first existing
//! local cache under `bin/` (`points_data_v2.rgc`, `points_data.rgc`,
//! `post-cis_ru_points_v2.rgc`). Without a cache the benchmark prints
//! instructions and registers nothing, so `cargo bench` still succeeds on a
//! fresh checkout.
//!
//! Run a baseline:
//!
//! ```sh
//! RGEOCACHE_BENCH_CACHE=$PWD/bin/points_data_v2.rgc \
//!     cargo bench --manifest-path server_rs/Cargo.toml --bench reverse_geocode \
//!     -- --save-baseline master
//! ```
//!
//! and compare a later run against it with `-- --baseline master`.
//!
//! Two layers are measured:
//!
//! * `core/*` drives [`Geocoder::find`] directly, isolating the KD-tree
//!   traversal, border fallback and string resolution.
//! * `http/*` drives the real `/rgeocode/address` and `/rgeocode/multiaddress`
//!   handlers through the in-process ntex test service, adding body parsing,
//!   chunk scheduling, JSON serialization and handler overhead.
//!
//! Query fixtures are generated from the cache with a fixed-seed PRNG, so the
//! same cache always produces the same queries and runs are comparable.
//! Comparisons are only meaningful on the same machine, cache file and page
//! cache state.

use std::collections::BTreeMap;
use std::hint::black_box;
use std::path::PathBuf;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use criterion::measurement::WallTime;
use criterion::{
    criterion_group, criterion_main, BatchSize, BenchmarkGroup, Criterion, Throughput,
};
use ntex::http::header;
use ntex::util::Bytes;
use ntex::web::types::PayloadConfig;
use ntex::web::{test, App, WebAppConfig};
use rayon::prelude::*;
use rayon::{ThreadPool, ThreadPoolBuilder};

use rgeocache_server::cache::CacheFile;
use rgeocache_server::geocoder::{Geocoder, Info};
use rgeocache_server::server::{self, AppState, Metrics};

/// Cache names tried under `bin/` (relative to `server_rs/`) when
/// `RGEOCACHE_BENCH_CACHE` is unset. The first existing file wins.
const DEFAULT_CACHES: &[&str] = &[
    "../bin/points_data_v2.rgc",
    "../bin/points_data.rgc",
    "../bin/post-cis_ru_points_v2.rgc",
];

/// Reverse-geocoding search radius, matching the server default.
const SEARCH_RADIUS: f64 = 0.01;

/// Number of single-lookup fixtures.
const HIT_COUNT: usize = 4096;
const BORDER_COUNT: usize = 1024;
const MISS_COUNT: usize = 1024;

/// Batch sizes for the batch benchmarks.
const BATCH_SMALL: usize = 100;
const BATCH_LARGE: usize = 10_000;

/// Points sampled from the cache to locate its most densely populated cell.
const DENSE_SAMPLE_COUNT: usize = 262_144;
/// Coarse cell size used to find the dense fixture, in degrees.
const DENSE_CELL_DEGREES: f64 = 0.02;

/// Largest request body accepted by the benchmark app; the server default is
/// 64 MiB, a 10k-address JSON body is well below that.
const MAX_REQUEST_SIZE: usize = 32 * 1024 * 1024;

#[derive(Clone, Copy, Debug)]
struct Query {
    lat: f64,
    lon: f64,
}

struct Fixtures {
    /// Coordinates that resolve to a cached point.
    hits: Vec<Query>,
    /// Coordinates with no point in range but inside a country/region polygon.
    border: Vec<Query>,
    /// Coordinates outside every point and border polygon.
    misses: Vec<Query>,
    /// Hits sampled from the cache's most densely populated coarse cell, the
    /// urban workload where the pruned traversal pays off most.
    dense: Vec<Query>,
    batch_small: Vec<Query>,
    batch_large: Vec<Query>,
    /// Urban batch: all dense-city hits.
    batch_dense: Vec<Query>,
    /// Sparse/mixed batch: 60% hits and 40% border-only lookups, the workload
    /// where country/region containment dominates.
    batch_border: Vec<Query>,
}

/// Small deterministic PRNG (xorshift64*), so the benchmark needs no `rand`
/// dependency and every run produces the same fixtures.
struct Rng(u64);

impl Rng {
    fn new(seed: u64) -> Self {
        Self(seed)
    }

    fn next_u64(&mut self) -> u64 {
        let mut x = self.0;
        x ^= x >> 12;
        x ^= x << 25;
        x ^= x >> 27;
        self.0 = x;
        x.wrapping_mul(0x2545_f491_4f6c_dd1d)
    }

    /// Uniform value in `[0, 1)`.
    fn next_f64(&mut self) -> f64 {
        (self.next_u64() >> 11) as f64 / (1u64 << 53) as f64
    }

    fn below(&mut self, upper: usize) -> usize {
        (self.next_u64() % upper as u64) as usize
    }
}

fn cache_path() -> Option<PathBuf> {
    if let Ok(value) = std::env::var("RGEOCACHE_BENCH_CACHE") {
        let path = PathBuf::from(value);
        if path.is_file() {
            return Some(path);
        }
        eprintln!(
            "reverse_geocode benchmark skipped: RGEOCACHE_BENCH_CACHE={} is not a file",
            path.display()
        );
        return None;
    }

    let manifest_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    for candidate in DEFAULT_CACHES {
        let path = manifest_dir.join(candidate);
        if path.is_file() {
            return Some(path);
        }
    }

    eprintln!("reverse_geocode benchmark skipped: no v2 cache file found.");
    eprintln!(
        "Set RGEOCACHE_BENCH_CACHE to a .rgc file, or put one at one of {}.",
        DEFAULT_CACHES
            .iter()
            .map(|candidate| manifest_dir.join(candidate).display().to_string())
            .collect::<Vec<_>>()
            .join(", ")
    );
    None
}

fn geo_threads() -> usize {
    std::env::var("RGEOCACHE_BENCH_GEO_THREADS")
        .ok()
        .and_then(|value| value.parse::<usize>().ok())
        .filter(|&n| n > 0)
        .unwrap_or_else(|| {
            std::thread::available_parallelism()
                .map(|n| n.get())
                .unwrap_or(1)
        })
}

fn normalize_lon(lon: f64) -> f64 {
    (lon + 180.0).rem_euclid(360.0) - 180.0
}

/// Coordinates close enough to a cached point that `find` resolves to a point.
///
/// Each query is sampled uniformly from the point table and jittered within
/// half the search radius, so the closest point stays the sampled one in
/// practically all cases. The caller verifies the result before benchmarking.
fn build_hits(cache: &CacheFile) -> Vec<Query> {
    let mut rng = Rng::new(0x9e37_79b9_7f4a_7c15);
    let mut queries = Vec::with_capacity(HIT_COUNT);
    for _ in 0..HIT_COUNT {
        let point = cache.point_at(rng.below(cache.num_points));
        let lat = (point.lat + (rng.next_f64() * 2.0 - 1.0) * 0.005).clamp(-90.0, 90.0);
        let lon = normalize_lon(point.lon + (rng.next_f64() * 2.0 - 1.0) * 0.005);
        queries.push(Query { lat, lon });
    }
    queries
}

/// Hit queries sampled from the most populated coarse cell of the cache.
///
/// The uniform `hits` fixture is dominated by sparse road/building points;
/// this fixture is the urban case where one lookup sees hundreds or thousands
/// of candidates and the pruned traversal has the most to skip.
fn build_dense_queries(cache: &CacheFile) -> Vec<Query> {
    let stride = (cache.num_points / DENSE_SAMPLE_COUNT).max(1);
    let mut samples = Vec::with_capacity(DENSE_SAMPLE_COUNT);
    let mut index = 0;
    while index < cache.num_points {
        let point = cache.point_at(index);
        samples.push((point.lon, point.lat));
        index += stride;
    }

    let mut cells: BTreeMap<(i64, i64), Vec<usize>> = BTreeMap::new();
    for (sample_index, &(lon, lat)) in samples.iter().enumerate() {
        let key = (
            (lon / DENSE_CELL_DEGREES).floor() as i64,
            (lat / DENSE_CELL_DEGREES).floor() as i64,
        );
        cells.entry(key).or_default().push(sample_index);
    }
    let Some(densest) = cells.into_values().max_by_key(|indices| indices.len()) else {
        return Vec::new();
    };

    let mut rng = Rng::new(0xd1ce_c0de_5eed_1234);
    let mut queries = Vec::with_capacity(HIT_COUNT);
    for _ in 0..HIT_COUNT {
        let (lon, lat) = samples[densest[rng.below(densest.len())]];
        let lat = (lat + (rng.next_f64() * 2.0 - 1.0) * 0.005).clamp(-90.0, 90.0);
        let lon = normalize_lon(lon + (rng.next_f64() * 2.0 - 1.0) * 0.005);
        queries.push(Query { lat, lon });
    }
    queries
}

/// Coordinates outside every point's search radius but inside a border
/// polygon, exercising the region/country fallback.
fn build_border_queries(geocoder: &Geocoder, hits: &[Query]) -> Vec<Query> {
    let mut rng = Rng::new(0xb502_6f5a_a966_19e9);
    let mut queries = Vec::with_capacity(BORDER_COUNT);
    let mut attempts = 0usize;
    let max_attempts = BORDER_COUNT * 2000;

    while queries.len() < BORDER_COUNT && attempts < max_attempts {
        attempts += 1;
        let base = hits[rng.below(hits.len())];
        let angle = rng.next_f64() * std::f64::consts::TAU;
        // 0.02-0.05 degrees away: outside the 0.01 search radius.
        let distance = 0.02 + rng.next_f64() * 0.03;
        let lat = (base.lat + distance * angle.sin()).clamp(-90.0, 90.0);
        let lon = normalize_lon(base.lon + distance * angle.cos());

        if let Some(info) = geocoder.find(lat, lon) {
            if info.weight == 0 && (!info.country.is_empty() || !info.region.is_empty()) {
                queries.push(Query { lat, lon });
            }
        }
    }

    eprintln!(
        "border fixtures: {} of {} requested ({} attempts)",
        queries.len(),
        BORDER_COUNT,
        attempts
    );
    queries
}

/// Coordinates outside every point and border polygon.
fn build_misses(geocoder: &Geocoder) -> Vec<Query> {
    let mut rng = Rng::new(0x2545_f491_4f6c_dd1d);
    let mut queries = Vec::with_capacity(MISS_COUNT);
    let mut attempts = 0usize;
    let max_attempts = MISS_COUNT * 20_000;

    while queries.len() < MISS_COUNT && attempts < max_attempts {
        attempts += 1;
        let lat = -85.0 + rng.next_f64() * 170.0;
        let lon = -180.0 + rng.next_f64() * 360.0;
        if geocoder.find(lat, lon).is_none() {
            queries.push(Query { lat, lon });
        }
    }

    eprintln!(
        "miss fixtures: {} of {} requested ({} attempts)",
        queries.len(),
        MISS_COUNT,
        attempts
    );
    queries
}

/// 95% hits and 5% misses, the mix a real multiaddress request roughly sees.
fn build_batch(rng: &mut Rng, hits: &[Query], misses: &[Query], size: usize) -> Vec<Query> {
    let mut queries = Vec::with_capacity(size);
    for index in 0..size {
        if index % 20 == 19 {
            queries.push(misses[rng.below(misses.len())]);
        } else {
            queries.push(hits[rng.below(hits.len())]);
        }
    }
    queries
}

fn build_fixtures(geocoder: &Geocoder, cache: &CacheFile) -> Fixtures {
    let hits = build_hits(cache);
    let unresolved = hits
        .iter()
        .filter(|query| {
            !geocoder
                .find(query.lat, query.lon)
                .is_some_and(|info| info.weight > 0)
        })
        .count();
    if unresolved > 0 {
        eprintln!(
            "warning: {unresolved}/{} hit fixtures did not resolve to a cached point",
            hits.len()
        );
    }

    let border = build_border_queries(geocoder, &hits);
    let misses = build_misses(geocoder);
    let dense = build_dense_queries(cache);

    let mut rng = Rng::new(0x94d0_49bb_1331_11eb);
    let batch_small = build_batch(&mut rng, &hits, &misses, BATCH_SMALL);
    let batch_large = build_batch(&mut rng, &hits, &misses, BATCH_LARGE);

    // Urban batch: only dense-cell hits.
    let mut batch_dense = Vec::with_capacity(BATCH_LARGE);
    for _ in 0..BATCH_LARGE {
        batch_dense.push(dense[rng.below(dense.len())]);
    }

    // Sparse/mixed batch: 40% border-only lookups, 60% hits.
    let mut batch_border = Vec::with_capacity(BATCH_LARGE);
    for index in 0..BATCH_LARGE {
        if index % 5 < 2 {
            batch_border.push(border[rng.below(border.len())]);
        } else {
            batch_border.push(hits[rng.below(hits.len())]);
        }
    }

    eprintln!(
        "fixtures: {} hits, {} dense, {} border-only, {} misses, batches {}/{}/dense/border",
        hits.len(),
        dense.len(),
        border.len(),
        misses.len(),
        batch_small.len(),
        batch_large.len()
    );

    Fixtures {
        hits,
        border,
        misses,
        dense,
        batch_small,
        batch_large,
        batch_dense,
        batch_border,
    }
}

fn empty_info() -> Info {
    Info {
        name: String::new(),
        street: String::new(),
        house_number: String::new(),
        city: String::new(),
        region: String::new(),
        country: String::new(),
        weight: 0,
    }
}

fn bench_find_one(
    group: &mut BenchmarkGroup<'_, WallTime>,
    name: &str,
    queries: &[Query],
    geocoder: &Geocoder,
) {
    if queries.is_empty() {
        return;
    }

    let mut cursor = 0usize;
    group.bench_function(name, |bencher| {
        bencher.iter(|| {
            let query = queries[cursor % queries.len()];
            cursor = cursor.wrapping_add(1);
            black_box(geocoder.find(black_box(query.lat), black_box(query.lon)))
        })
    });
}

fn bench_core(c: &mut Criterion, geocoder: &Geocoder, pool: &ThreadPool, fixtures: &Fixtures) {
    let mut group = c.benchmark_group("core/find");
    group.sample_size(100);
    group.warm_up_time(Duration::from_secs(1));
    group.measurement_time(Duration::from_secs(5));
    group.throughput(Throughput::Elements(1));
    bench_find_one(&mut group, "hit", &fixtures.hits, geocoder);
    bench_find_one(&mut group, "hit_dense", &fixtures.dense, geocoder);
    bench_find_one(&mut group, "border", &fixtures.border, geocoder);
    bench_find_one(&mut group, "miss", &fixtures.misses, geocoder);
    group.finish();

    let mut group = c.benchmark_group("core/batch_serial");
    group.sample_size(20);
    group.warm_up_time(Duration::from_secs(1));
    group.measurement_time(Duration::from_secs(5));
    for (name, queries) in [
        ("100", &fixtures.batch_small),
        ("10000", &fixtures.batch_large),
    ] {
        group.throughput(Throughput::Elements(queries.len() as u64));
        group.bench_function(name, |bencher| {
            bencher.iter(|| {
                let mut found = 0usize;
                for query in queries {
                    found += geocoder.find(query.lat, query.lon).is_some() as usize;
                }
                black_box(found)
            })
        });
    }
    group.finish();

    let mut group = c.benchmark_group("core/batch_parallel");
    group.sample_size(20);
    group.warm_up_time(Duration::from_secs(1));
    group.measurement_time(Duration::from_secs(5));
    for (name, queries) in [
        ("100", &fixtures.batch_small),
        ("10000", &fixtures.batch_large),
        ("dense_10000", &fixtures.batch_dense),
        ("border_10000", &fixtures.batch_border),
    ] {
        if queries.is_empty() {
            continue;
        }
        group.throughput(Throughput::Elements(queries.len() as u64));
        group.bench_function(name, |bencher| {
            bencher.iter(|| {
                let body = pool.install(|| {
                    let infos: Vec<Info> = queries
                        .par_iter()
                        .map(|query| {
                            geocoder
                                .find(query.lat, query.lon)
                                .unwrap_or_else(empty_info)
                        })
                        .collect();

                    // Mirrors the handler's chunk serialization: one JSON
                    // object per address, concatenated without a per-object
                    // allocation.
                    let mut body = Vec::with_capacity(infos.len() * 96);
                    for info in &infos {
                        serde_json::to_writer(&mut body, info).expect("serialize reverse result");
                    }
                    body
                });
                black_box(body)
            })
        });
    }
    group.finish();
}

fn bench_http(
    c: &mut Criterion,
    geocoder: Arc<Geocoder>,
    pool: Arc<ThreadPool>,
    fixtures: &Fixtures,
) {
    let state = AppState {
        geocoder,
        geo_pool: pool,
        forward_geocoder: Arc::new(OnceLock::new()),
        road_graph: None,
        metrics: Metrics::new(300).expect("benchmark metrics"),
    };

    // The ntex test service needs a runtime; criterion's async bencher runs
    // each request future on this one. It must outlive every benchmark.
    let runtime = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .enable_all()
        .build()
        .expect("benchmark tokio runtime");

    let app = runtime.block_on(async move {
        test::init_service_st(
            state,
            App::<AppState>::new()
                .with_config(WebAppConfig::new().set_value(PayloadConfig::new(MAX_REQUEST_SIZE)))
                .route(
                    "/rgeocode/address/{lat}/{lon}",
                    ntex::web::get().to_with_state(server::rgeocode_handler),
                )
                .route(
                    "/rgeocode/multiaddress",
                    ntex::web::post().to_with_state(server::rgeocode_multi_handler),
                ),
        )
        .await
    });

    let mut group = c.benchmark_group("http/address");
    group.sample_size(50);
    group.warm_up_time(Duration::from_secs(1));
    group.measurement_time(Duration::from_secs(5));
    group.throughput(Throughput::Elements(1));

    let mut cursor = 0usize;
    group.bench_function("single", |bencher| {
        bencher.to_async(&runtime).iter_batched(
            || {
                let query = fixtures.hits[cursor % fixtures.hits.len()];
                cursor = cursor.wrapping_add(1);
                test::TestRequest::get()
                    .uri(&format!("/rgeocode/address/{}/{}", query.lat, query.lon))
                    .to_request()
            },
            |request| async {
                let response = test::call_service(&app, request).await;
                black_box(test::read_body(response).await)
            },
            BatchSize::SmallInput,
        )
    });
    group.finish();

    let mut group = c.benchmark_group("http/multiaddress");
    group.sample_size(20);
    group.warm_up_time(Duration::from_secs(1));
    group.measurement_time(Duration::from_secs(5));

    for (name, queries) in [
        ("100", &fixtures.batch_small),
        ("10000", &fixtures.batch_large),
        ("dense_10000", &fixtures.batch_dense),
        ("border_10000", &fixtures.batch_border),
    ] {
        if queries.is_empty() {
            continue;
        }
        let coordinates: Vec<[f64; 2]> = queries.iter().map(|q| [q.lat, q.lon]).collect();
        let body = Bytes::from(serde_json::to_vec(&coordinates).expect("serialize batch body"));
        group.throughput(Throughput::Elements(queries.len() as u64));
        group.bench_function(name, |bencher| {
            bencher.to_async(&runtime).iter_batched(
                || {
                    test::TestRequest::post()
                        .uri("/rgeocode/multiaddress")
                        .header(header::CONTENT_TYPE, "application/json")
                        .payload(body.clone())
                        .to_request()
                },
                |request| async {
                    let response = test::call_service(&app, request).await;
                    black_box(test::read_body(response).await)
                },
                BatchSize::SmallInput,
            )
        });
    }
    group.finish();
}

fn bench_main(c: &mut Criterion) {
    let Some(path) = cache_path() else {
        return;
    };

    let cache = CacheFile::open(path.to_str().expect("cache path is valid UTF-8"))
        .unwrap_or_else(|error| panic!("failed to open cache {}: {error}", path.display()));
    let num_points = cache.num_points;
    let num_zones = cache.zones.len();
    let date_created = cache.date_created.clone();
    let locale = cache.locale.clone();
    if num_points == 0 {
        eprintln!(
            "reverse_geocode benchmark skipped: {} has no points",
            path.display()
        );
        return;
    }

    let geocoder =
        Arc::new(Geocoder::load(Arc::new(cache), SEARCH_RADIUS).expect("load reverse geocoder"));
    eprintln!(
        "benchmark cache: {} ({num_points} points, {num_zones} zones, date={date_created:?}, locale={locale:?})",
        path.display()
    );

    let fixtures = build_fixtures(&geocoder, &geocoder.cache);

    let threads = geo_threads();
    eprintln!("geocoding pool threads: {threads}");
    let pool = Arc::new(
        ThreadPoolBuilder::new()
            .num_threads(threads)
            .thread_name(|index| format!("bench-geo-{index}"))
            .build()
            .expect("build benchmark geocoding pool"),
    );

    bench_core(c, &geocoder, &pool, &fixtures);
    bench_http(c, geocoder, pool, &fixtures);
}

criterion_group!(benches, bench_main);
criterion_main!(benches);
