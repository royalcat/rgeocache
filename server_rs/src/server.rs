//! ntex HTTP server handlers and metrics.

use crate::forward_geocoder::{
    ForwardGeocoder, GeocodeKindFilter, SearchRequest, StructuredQuery, Suggestion, DEFAULT_LIMIT,
    MAX_LIMIT, MAX_QUERY_LEN,
};
use crate::geocoder::{Geocoder, Info};
use crate::road_graph::{self, BBox, RoadGraph};
use async_rayon::AsyncThreadPool;
use async_stream::{stream, try_stream};
use futures::{Stream, StreamExt};
use geo::MultiPolygon;
use ntex::http::header;
use ntex::util::Bytes;
use ntex::web::{self, middleware::DefaultHeaders, HttpResponse};
use prometheus::{
    Counter, Encoder, Histogram, HistogramOpts, IntGauge, Opts, Registry, TextEncoder,
};
use rayon::prelude::*;
use rayon::ThreadPool;
use std::collections::{BTreeSet, HashMap, VecDeque};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Instant;
use time::format_description::well_known::Rfc3339;
use time::{OffsetDateTime, UtcOffset};

// ---------------------------------------------------------------------------
// Application state
// ---------------------------------------------------------------------------

/// Application state shared by the HTTP handlers.
///
/// ntex 4 passes this as per-worker service state: the server factory clones
/// it once per worker, and `web::State` is what lets routes be registered with
/// `to_with_state`. All fields are cheap clones over shared state, so every
/// worker still uses the same geocoder, forward-index lock and metrics
/// registry.
#[derive(Clone)]
pub struct AppState {
    pub geocoder: Arc<Geocoder>,
    /// Thread pool that resolves `/rgeocode/multiaddress` chunks.
    ///
    /// Kept separate from rayon's global pool, which the forward-index build
    /// uses: building an index would otherwise compete with request handling,
    /// and a request backlog would delay indexing. `MULTIADDRESS_CHUNK`
    /// documents how work is split onto this pool.
    pub geo_pool: Arc<ThreadPool>,
    /// `Err` carries the build failure so the handler can answer 503 instead of
    /// blocking forever on a `OnceLock` that will never be filled. While the
    /// lock is still empty the handler answers 503 with `Retry-After` rather
    /// than blocking an ntex worker for the duration of the build.
    pub forward_geocoder: Arc<OnceLock<Result<Arc<ForwardGeocoder>, String>>>,
    /// Parsed road graph section of the loaded cache, when present.
    pub road_graph: Option<Arc<RoadGraph>>,
    pub metrics: Metrics,
}

impl web::State for AppState {
    type Error = web::DefaultError;
}

/// Single-threaded geocoding pool for tests.
///
/// One thread makes chunk execution order deterministic, so tests can assert
/// that concurrent batch requests take turns instead of running one batch to
/// completion first.
#[cfg(test)]
fn test_geo_pool() -> Arc<ThreadPool> {
    Arc::new(
        rayon::ThreadPoolBuilder::new()
            .num_threads(1)
            .build()
            .expect("test geocoding pool"),
    )
}

/// Response header carrying the loaded cache's `date_created` timestamp, so a
/// client can tell when the served cache was updated.
pub const CACHE_DATE_HEADER: &str = "X-Cache-Date";

/// Builds the middleware that sets [`CACHE_DATE_HEADER`] on every response.
///
/// The stored timestamp is normalized to UTC first, so a cache whose metadata
/// carries a numeric offset (older caches generated in a local timezone) is
/// still advertised as an RFC3339 UTC instant. An empty timestamp (a legacy
/// cache without metadata) or one that is not RFC3339 yields middleware that
/// adds nothing, so a malformed cache cannot panic a worker at startup.
pub fn cache_date_headers(date_created: &str) -> DefaultHeaders {
    let middleware = DefaultHeaders::new();
    let Some(date) = utc_cache_date(date_created) else {
        return middleware;
    };
    middleware.header(CACHE_DATE_HEADER, date)
}

/// Parses an RFC3339 timestamp and renders it in UTC, or returns `None` when
/// the value is empty or malformed.
fn utc_cache_date(date_created: &str) -> Option<String> {
    if date_created.is_empty() {
        return None;
    }
    OffsetDateTime::parse(date_created, &Rfc3339)
        .ok()?
        .to_offset(UtcOffset::UTC)
        .format(&Rfc3339)
        .ok()
}

// ---------------------------------------------------------------------------
// Metrics (always on)
// ---------------------------------------------------------------------------

/// Largest value observed in a sliding window, without a background task.
///
/// The window is split into one slot per second: an observation replaces its
/// slot when it belongs to another second and otherwise keeps the larger
/// value. [`WindowedMax::max`] therefore returns the exact maximum over the
/// last `window_secs` seconds (the maximum over per-second maxima is the
/// maximum), and drops expired slots, so a scrape after a quiet period sees
/// the window decay instead of the last spike. This makes `max_over_time()`
/// reporting work even though a Prometheus scrape cannot observe every
/// request.
struct WindowedMax {
    started: Instant,
    window_secs: u64,
    slots: Mutex<Vec<WindowSlot>>,
}

#[derive(Clone, Copy)]
struct WindowSlot {
    second: u64,
    max: u64,
}

impl WindowedMax {
    fn new(window_secs: u64) -> Self {
        let window_secs = window_secs.max(1);
        Self {
            started: Instant::now(),
            window_secs,
            slots: Mutex::new(vec![WindowSlot { second: 0, max: 0 }; window_secs as usize]),
        }
    }

    /// Records one observed value for the current second.
    fn observe(&self, value: u64) {
        self.observe_at(self.started.elapsed().as_secs(), value);
    }

    /// Records a value for an explicit monotonic second; tests use this to
    /// exercise expiry without waiting in real time.
    fn observe_at(&self, second: u64, value: u64) {
        let mut slots = self.slots.lock().unwrap_or_else(|err| err.into_inner());
        let slot = &mut slots[(second % self.window_secs) as usize];
        if slot.second == second {
            slot.max = slot.max.max(value);
        } else {
            *slot = WindowSlot { second, max: value };
        }
    }

    /// Returns the largest value observed within the current window.
    fn max(&self) -> u64 {
        self.max_at(self.started.elapsed().as_secs())
    }

    fn max_at(&self, second: u64) -> u64 {
        let slots = self.slots.lock().unwrap_or_else(|err| err.into_inner());
        slots
            .iter()
            .filter(|slot| second.saturating_sub(slot.second) < self.window_secs)
            .map(|slot| slot.max)
            .max()
            .unwrap_or(0)
    }
}

#[derive(Clone)]
pub struct Metrics {
    pub requests_single: Counter,
    pub requests_multi: Counter,
    pub addresses_total: Counter,
    pub lookup_duration: Histogram,
    pub fgeocode_requests: Counter,
    pub fgeocode_suggest_requests: Counter,
    pub fgeocode_duration: Histogram,
    pub fgeocode_results: Histogram,
    pub fgeocode_zero_results: Counter,
    pub fgeocode_index_build_duration: Histogram,
    pub fgeocode_index_built: Counter,
    pub fgeocode_index_reused: Counter,
    pub fgeocode_index_failures: Counter,
    pub roadgraph_requests: Counter,
    pub roadgraph_duration: Histogram,
    pub roadgraph_edges: Histogram,
    pub roadgraph_truncated: Counter,
    pub points_requests: Counter,
    pub points_duration: Histogram,
    pub points_returned: Histogram,
    pub points_truncated: Counter,
    /// Number of addresses per `/rgeocode/multiaddress` request.
    pub multi_batch_size: Histogram,
    /// Time a `/rgeocode/multiaddress` chunk waited in the geocoding pool
    /// queue before a worker started it.
    pub multi_chunk_wait: Histogram,
    /// Largest multiaddress batch in the configured window; refreshed from the
    /// internal window state at scrape time so it expires without traffic.
    pub multi_batch_size_max: IntGauge,
    multi_batch_window: Arc<WindowedMax>,
    registry: Registry,
}

impl Metrics {
    pub fn new(metrics_window_seconds: u64) -> Result<Self, Box<dyn std::error::Error>> {
        let registry = Registry::new();

        let mut single_opts =
            Opts::new("rgeocode_requests_total", "Total reverse geocode requests");
        single_opts.const_labels = HashMap::from([("endpoint".into(), "address".into())]);
        let requests_single = Counter::with_opts(single_opts)?;
        registry.register(Box::new(requests_single.clone()))?;

        let mut multi_opts = Opts::new("rgeocode_requests_total", "Total reverse geocode requests");
        multi_opts.const_labels = HashMap::from([("endpoint".into(), "multiaddress".into())]);
        let requests_multi = Counter::with_opts(multi_opts)?;
        registry.register(Box::new(requests_multi.clone()))?;

        let addresses_total = Counter::new(
            "rgeocode_addresses_total",
            "Total individual addresses resolved",
        )?;
        registry.register(Box::new(addresses_total.clone()))?;

        let lookup_duration = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_lookup_duration_seconds",
                "Reverse geocode lookup duration",
            )
            .buckets(vec![0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1]),
        )?;
        registry.register(Box::new(lookup_duration.clone()))?;

        let fgeocode_requests = Counter::new(
            "rgeocode_fgeocode_requests_total",
            "Total forward geocode requests",
        )?;
        registry.register(Box::new(fgeocode_requests.clone()))?;

        let fgeocode_suggest_requests = Counter::new(
            "rgeocode_fgeocode_suggest_requests_total",
            "Total forward geocode autocomplete requests",
        )?;
        registry.register(Box::new(fgeocode_suggest_requests.clone()))?;

        let fgeocode_duration = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_fgeocode_search_duration_seconds",
                "Forward geocode search duration",
            )
            .buckets(vec![0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5]),
        )?;
        registry.register(Box::new(fgeocode_duration.clone()))?;

        let fgeocode_results = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_fgeocode_results",
                "Number of results returned per forward geocode request",
            )
            .buckets(vec![0.0, 1.0, 2.0, 3.0, 5.0, 10.0, 20.0, 50.0, 100.0]),
        )?;
        registry.register(Box::new(fgeocode_results.clone()))?;

        let fgeocode_zero_results = Counter::new(
            "rgeocode_fgeocode_zero_results_total",
            "Forward geocode requests that returned no results",
        )?;
        registry.register(Box::new(fgeocode_zero_results.clone()))?;

        let fgeocode_index_build_duration = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_fgeocode_index_build_duration_seconds",
                "Time spent building the forward geocoder index",
            )
            .buckets(vec![0.0, 1.0, 5.0, 10.0, 30.0, 60.0, 120.0, 300.0]),
        )?;
        registry.register(Box::new(fgeocode_index_build_duration.clone()))?;

        let fgeocode_index_built = Counter::new(
            "rgeocode_fgeocode_index_built_total",
            "Forward geocoder index builds",
        )?;
        registry.register(Box::new(fgeocode_index_built.clone()))?;

        let fgeocode_index_reused = Counter::new(
            "rgeocode_fgeocode_index_reused_total",
            "Forward geocoder index reuses",
        )?;
        registry.register(Box::new(fgeocode_index_reused.clone()))?;

        let fgeocode_index_failures = Counter::new(
            "rgeocode_fgeocode_index_failures_total",
            "Forward geocoder index build failures",
        )?;
        registry.register(Box::new(fgeocode_index_failures.clone()))?;

        let roadgraph_requests = Counter::new(
            "rgeocode_roadgraph_requests_total",
            "Total road graph bbox requests",
        )?;
        registry.register(Box::new(roadgraph_requests.clone()))?;

        let roadgraph_duration = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_roadgraph_duration_seconds",
                "Road graph bbox query duration",
            )
            .buckets(vec![0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5]),
        )?;
        registry.register(Box::new(roadgraph_duration.clone()))?;

        let roadgraph_edges = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_roadgraph_edges",
                "Number of graph edges returned per bbox request",
            )
            .buckets(vec![
                0.0, 1.0, 10.0, 50.0, 100.0, 500.0, 1000.0, 5000.0, 10000.0, 50000.0,
            ]),
        )?;
        registry.register(Box::new(roadgraph_edges.clone()))?;

        let roadgraph_truncated = Counter::new(
            "rgeocode_roadgraph_truncated_total",
            "Road graph bbox requests truncated at the edge limit",
        )?;
        registry.register(Box::new(roadgraph_truncated.clone()))?;

        let points_requests = Counter::new(
            "rgeocode_points_requests_total",
            "Total reverse geocoding point listing requests",
        )?;
        registry.register(Box::new(points_requests.clone()))?;

        let points_duration = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_points_duration_seconds",
                "Reverse geocoding point listing duration",
            )
            .buckets(vec![0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5]),
        )?;
        registry.register(Box::new(points_duration.clone()))?;

        let points_returned = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_points_returned",
                "Number of cache points returned per listing request",
            )
            .buckets(vec![
                0.0, 1.0, 10.0, 50.0, 100.0, 500.0, 1000.0, 5000.0, 10000.0,
            ]),
        )?;
        registry.register(Box::new(points_returned.clone()))?;

        let points_truncated = Counter::new(
            "rgeocode_points_truncated_total",
            "Point listing requests truncated at the limit",
        )?;
        registry.register(Box::new(points_truncated.clone()))?;

        let multi_batch_size = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_multiaddress_batch_size",
                "Number of addresses per /rgeocode/multiaddress request",
            )
            .buckets(vec![
                1.0, 2.0, 5.0, 10.0, 25.0, 50.0, 100.0, 250.0, 500.0, 1000.0, 2500.0, 5000.0,
                10000.0, 25000.0, 50000.0, 100000.0,
            ]),
        )?;
        registry.register(Box::new(multi_batch_size.clone()))?;

        let multi_chunk_wait = Histogram::with_opts(
            HistogramOpts::new(
                "rgeocode_multiaddress_chunk_wait_seconds",
                "Time a /rgeocode/multiaddress chunk waited for a geocoding pool worker",
            )
            .buckets(vec![
                0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 5.0,
            ]),
        )?;
        registry.register(Box::new(multi_chunk_wait.clone()))?;

        let multi_batch_size_max = IntGauge::with_opts(Opts::new(
            "rgeocode_multiaddress_batch_size_max",
            format!(
                "Largest /rgeocode/multiaddress batch observed in the last \
                 {metrics_window_seconds} seconds"
            ),
        ))?;
        registry.register(Box::new(multi_batch_size_max.clone()))?;

        Ok(Self {
            requests_single,
            requests_multi,
            addresses_total,
            lookup_duration,
            fgeocode_requests,
            fgeocode_suggest_requests,
            fgeocode_duration,
            fgeocode_results,
            fgeocode_zero_results,
            fgeocode_index_build_duration,
            fgeocode_index_built,
            fgeocode_index_reused,
            fgeocode_index_failures,
            roadgraph_requests,
            roadgraph_duration,
            roadgraph_edges,
            roadgraph_truncated,
            points_requests,
            points_duration,
            points_returned,
            points_truncated,
            multi_batch_size,
            multi_chunk_wait,
            multi_batch_size_max,
            multi_batch_window: Arc::new(WindowedMax::new(metrics_window_seconds)),
            registry,
        })
    }

    /// Records the size of one `/rgeocode/multiaddress` request.
    pub fn observe_multi_batch(&self, size: usize) {
        self.multi_batch_size.observe(size as f64);
        self.multi_batch_window.observe(size as u64);
    }

    pub fn encode(&self) -> Result<String, Box<dyn std::error::Error>> {
        // Sliding-window gauges are refreshed per scrape so they expire even
        // when no request updates them.
        self.multi_batch_size_max
            .set(self.multi_batch_window.max() as i64);
        let encoder = TextEncoder::new();
        let metric_families = self.registry.gather();
        let mut buffer = Vec::new();
        encoder.encode(&metric_families, &mut buffer)?;
        Ok(String::from_utf8(buffer)?)
    }
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

/// GET /rgeocode/address/{lat}/{lon}
pub async fn rgeocode_handler(
    state: &AppState,
    _: (),
    path: web::types::Path<(String, String)>,
) -> HttpResponse {
    state.metrics.requests_single.inc();
    let _timer = state.metrics.lookup_duration.start_timer();

    let (lat_s, lon_s) = path.into_inner();
    let lat: f64 = match lat_s.parse() {
        Ok(v) => v,
        Err(_) => return HttpResponse::BadRequest().body("invalid latitude"),
    };
    let lon: f64 = match lon_s.parse() {
        Ok(v) => v,
        Err(_) => return HttpResponse::BadRequest().body("invalid longitude"),
    };

    match state.geocoder.find(lat, lon) {
        Some(info) => HttpResponse::Ok().json(&info),
        None => HttpResponse::NoContent().build(),
    }
}

/// Number of addresses one geocoding-pool job resolves.
///
/// This is the scheduling quantum of the pool. A batch request keeps only
/// [`MULTIADDRESS_IN_FLIGHT`] jobs submitted at a time, so however large the
/// batch, only a couple of chunks can sit in front of another request's chunk.
/// Rayon prefers its workers' local deques and steals over injected jobs
/// (`find_work`), so a single `par_iter` over a whole batch would keep every
/// thread busy until that batch finished and later requests would wait for it
/// in full — measured: a 10-point batch took 1.07 s while two 400k batches
/// were running. At 512 points a chunk takes roughly 2 ms of wall clock on a
/// 4-thread pool, so a waiting chunk is picked up quickly. The chunk
/// boundaries cost about 10 % on a lone huge batch (~1.7 s instead of ~1.5 s
/// for 400k points on 4 threads) — the price of bounded queueing delay.
const MULTIADDRESS_CHUNK: usize = 512;

/// POST /rgeocode/multiaddress — JSON array of [lat, lon] pairs.
pub async fn rgeocode_multi_handler(state: &AppState, _: (), body: Bytes) -> HttpResponse {
    // Bodies can be tens of megabytes; deserialize on the arbiter's blocking
    // pool so a few large batches cannot occupy every HTTP worker. That pool
    // is separate from `geo_pool`, so parsing never delays lookups.
    let parsed =
        ntex::rt::spawn_blocking(move || serde_json::from_slice::<Vec<[f64; 2]>>(&body)).await;
    let points = match parsed {
        Ok(Ok(points)) => points,
        Ok(Err(err)) => return HttpResponse::BadRequest().body(err.to_string()),
        Err(err) => {
            return HttpResponse::InternalServerError().body(format!("read task failed: {err}"))
        }
    };

    state.metrics.requests_multi.inc();
    state.metrics.observe_multi_batch(points.len());
    state.metrics.addresses_total.inc_by(points.len() as f64);

    HttpResponse::Ok()
        .content_type("application/json")
        .streaming(Box::pin(serialize_results(
            state.geo_pool.clone(),
            state.geocoder.clone(),
            state.metrics.clone(),
            points,
        )))
}

/// The empty address returned when nothing is found within the search radius.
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

/// Serializes one chunk as comma-separated JSON objects, without the array
/// brackets. Runs on the pool thread so the reactor only forwards bytes.
///
/// The lookups inside the chunk are parallel: chunking bounds how long one
/// request may hold the pool, it is not meant to serialize the work. Rayon's
/// split of this nested iterator stays inside the chunk, so a chunk is still
/// the largest unit the pool's FIFO queue sees.
fn serialize_chunk(geocoder: &Geocoder, points: &[[f64; 2]]) -> Result<Vec<u8>, serde_json::Error> {
    let infos: Vec<Info> = points
        .par_iter()
        .map(|[lat, lon]| geocoder.find(*lat, *lon).unwrap_or_else(empty_info))
        .collect();

    let mut body = Vec::with_capacity(infos.len() * 96);
    for (index, info) in infos.iter().enumerate() {
        if index > 0 {
            body.push(b',');
        }
        serde_json::to_writer(&mut body, info)?;
    }
    Ok(body)
}

/// Number of chunk jobs one batch request may keep in flight.
///
/// One would leave the pool idle between chunks: the wake-up, stream poll and
/// resubmission between two 512-point chunks cost about half a chunk on a
/// 4-CPU box (a 400k batch ran 2.0 s instead of 1.5 s). Two keeps the pool
/// fed while still bounding how much work of one request can precede another
/// request's chunk: a newcomer waits behind at most two chunks per running
/// batch.
const MULTIADDRESS_IN_FLIGHT: usize = 2;

/// Runs `work` over consecutive chunks of `items` on `pool`, keeping at most
/// [`MULTIADDRESS_IN_FLIGHT`] chunks of this request in flight and yielding
/// their results in input order.
///
/// The small window is the point: together with the pool's FIFO injection
/// queue it makes concurrent batch requests take turns instead of queueing
/// every chunk of the first request before the second is started. `work`
/// receives the time its chunk was submitted, so it can report queue wait.
///
/// One consequence of streaming: if the client disconnects, the body stream is
/// dropped and no further chunk is submitted (already submitted chunks run to
/// completion, since pool work cannot be cancelled).
fn chunk_results<T, R, F>(
    pool: Arc<ThreadPool>,
    items: Vec<T>,
    chunk_size: usize,
    work: F,
) -> impl Stream<Item = R>
where
    T: Send + 'static,
    R: Send + 'static,
    F: Fn(Vec<T>, Instant) -> R + Send + Sync + 'static,
{
    let work = Arc::new(work);
    let chunk_size = chunk_size.max(1);
    stream! {
        let mut items = items.into_iter();
        let mut in_flight = VecDeque::new();
        loop {
            while in_flight.len() < MULTIADDRESS_IN_FLIGHT {
                let chunk: Vec<T> = items.by_ref().take(chunk_size).collect();
                if chunk.is_empty() {
                    break;
                }
                let submitted = Instant::now();
                let work = work.clone();
                in_flight.push_back(pool.spawn_fifo_async(move || work(chunk, submitted)));
            }
            let Some(next) = in_flight.pop_front() else {
                break;
            };
            yield next.await;
        }
    }
}

/// Wraps chunk bodies into one JSON array, joining them with commas.
fn json_array<E>(
    chunks: impl Stream<Item = Result<Vec<u8>, E>>,
) -> impl Stream<Item = Result<Bytes, E>>
where
    E: std::error::Error + 'static,
{
    try_stream! {
        yield Bytes::from_static(b"[");
        let mut chunks = std::pin::pin!(chunks);
        let mut first = true;
        while let Some(chunk) = chunks.next().await {
            let chunk = chunk?;
            if chunk.is_empty() {
                continue;
            }
            if !first {
                yield Bytes::from_static(b",");
            }
            first = false;
            yield Bytes::from(chunk);
        }
        yield Bytes::from_static(b"]");
    }
}

fn serialize_results(
    pool: Arc<ThreadPool>,
    geocoder: Arc<Geocoder>,
    metrics: Metrics,
    points: Vec<[f64; 2]>,
) -> impl Stream<Item = Result<Bytes, serde_json::Error>> {
    let work = move |chunk: Vec<[f64; 2]>, submitted: Instant| {
        metrics
            .multi_chunk_wait
            .observe(submitted.elapsed().as_secs_f64());
        serialize_chunk(&geocoder, &chunk)
    };
    json_array(chunk_results(pool, points, MULTIADDRESS_CHUNK, work))
}

/// GET /metrics — Prometheus text format.
pub async fn metrics_handler(state: &AppState, _: ()) -> HttpResponse {
    match state.metrics.encode() {
        Ok(text) => HttpResponse::Ok()
            .header(header::CONTENT_TYPE, "text/plain; version=0.0.4")
            .body(text),
        Err(_) => HttpResponse::InternalServerError().build(),
    }
}

#[derive(Debug, serde::Deserialize)]
pub struct GeocodeQueryRequest {
    /// Free-text query. Optional when at least one structured field is given.
    q: Option<String>,
    /// Comma-separated object kinds to include: `zone`, `building`, `road`,
    /// `area` (aliases `z`/`b`/`r`/`a`). Absent means all kinds.
    kind: Option<String>,
    /// Maximum number of results, clamped to `1..=MAX_LIMIT`.
    limit: Option<usize>,
    /// Number of results to skip. Pagination is shallow (bounded by the
    /// collector's over-fetch), so a large offset yields fewer results.
    offset: Option<usize>,
    /// Include the full multipolygon for zone hits; defaults to true.
    include_polygon: Option<bool>,
    /// Structured address fields, each matched only against its own field.
    city: Option<String>,
    region: Option<String>,
    street: Option<String>,
    house: Option<String>,
    name: Option<String>,
}

#[derive(Debug, serde::Serialize)]
pub struct GeocodeResponse {
    results: Vec<GeocodeResponseItem>,
}

#[derive(Debug, serde::Serialize)]
pub struct GeocodeResponseItem {
    address_string: String,
    score: f32,
    point: [f64; 2],
    geo_type: String,
    country: String,
    #[serde(skip_serializing_if = "Option::is_none", default)]
    multipolygon: Option<MultiPolygon>,
}

pub async fn fgeocode_handle(
    state: &AppState,
    _: (),
    web::types::Query(query_params): web::types::Query<GeocodeQueryRequest>,
) -> impl web::Responder<AppState> {
    state.metrics.fgeocode_requests.inc();

    if query_params.q.as_deref().map_or(0, str::len) > MAX_QUERY_LEN {
        return HttpResponse::BadRequest().body("query too long");
    }

    let structured = StructuredQuery {
        city: query_params.city,
        region: query_params.region,
        street: query_params.street,
        house: query_params.house,
        name: query_params.name,
    };
    for value in [
        &structured.city,
        &structured.region,
        &structured.street,
        &structured.house,
        &structured.name,
    ]
    .into_iter()
    .flatten()
    {
        if value.len() > MAX_QUERY_LEN {
            return HttpResponse::BadRequest().body("structured field too long");
        }
    }
    let request = SearchRequest {
        query: query_params.q,
        structured,
        kind: query_params
            .kind
            .as_deref()
            .map(GeocodeKindFilter::from)
            .unwrap_or_default(),
        limit: query_params
            .limit
            .unwrap_or(DEFAULT_LIMIT)
            .clamp(1, MAX_LIMIT),
        offset: query_params.offset.unwrap_or(0),
        include_polygon: query_params.include_polygon.unwrap_or(true),
    };
    if request.query.as_deref().is_none_or(|q| q.trim().is_empty())
        && !request.structured.has_values()
    {
        return HttpResponse::BadRequest().body("q or a structured field is required");
    }

    // Do not block an ntex worker while the index builds: answer 503 and let
    // the client retry. A blocking `wait()` here would let a burst of forward
    // requests occupy every worker and stall reverse geocoding too.
    let forward_geocoder = match forward_geocoder(state) {
        Ok(geocoder) => geocoder,
        Err(response) => return response,
    };

    let _timer = state.metrics.fgeocode_duration.start_timer();
    let searched = ntex::rt::spawn_blocking(move || forward_geocoder.search(&request)).await;

    let results = match searched {
        Ok(Ok(result)) => result,
        Ok(Err(err)) => return HttpResponse::InternalServerError().body(err.to_string()),
        Err(err) => {
            return HttpResponse::InternalServerError().body(format!("search task failed: {err}"));
        }
    };

    state.metrics.fgeocode_results.observe(results.len() as f64);
    if results.is_empty() {
        state.metrics.fgeocode_zero_results.inc();
    }

    let resp = GeocodeResponse {
        results: results
            .into_iter()
            .map(|v| GeocodeResponseItem {
                address_string: v.address_string,
                score: v.score,
                point: [v.point.0, v.point.1],
                geo_type: v.geo_type.to_string(),
                country: v.country,
                multipolygon: v.multipolygon,
            })
            .collect(),
    };

    web::HttpResponse::Ok().json(&resp)
}

/// Fetch the ready forward geocoder or build the 503 response explaining why it
/// is not available yet.
#[allow(clippy::result_large_err)]
fn forward_geocoder(state: &AppState) -> Result<Arc<ForwardGeocoder>, HttpResponse> {
    match state.forward_geocoder.get() {
        Some(Ok(geocoder)) => Ok(geocoder.clone()),
        Some(Err(err)) => {
            Err(HttpResponse::ServiceUnavailable()
                .body(format!("forward geocoder unavailable: {err}")))
        }
        None => Err(HttpResponse::ServiceUnavailable()
            .header(header::RETRY_AFTER, "5")
            .body("forward geocoder index is still building")),
    }
}

#[derive(Debug, serde::Deserialize)]
pub struct AutocompleteQueryRequest {
    q: String,
    limit: Option<usize>,
}

#[derive(Debug, serde::Serialize)]
pub struct AutocompleteResponse {
    suggestions: Vec<Suggestion>,
}

pub async fn fgeocode_autocomplete_handle(
    state: &AppState,
    _: (),
    web::types::Query(query_params): web::types::Query<AutocompleteQueryRequest>,
) -> impl web::Responder<AppState> {
    state.metrics.fgeocode_suggest_requests.inc();

    if query_params.q.len() > MAX_QUERY_LEN {
        return HttpResponse::BadRequest().body("query too long");
    }

    let forward_geocoder = match forward_geocoder(state) {
        Ok(geocoder) => geocoder,
        Err(response) => return response,
    };

    let limit = query_params
        .limit
        .unwrap_or(DEFAULT_LIMIT)
        .clamp(1, MAX_LIMIT);
    let query = query_params.q;
    let suggested = ntex::rt::spawn_blocking(move || forward_geocoder.suggest(&query, limit)).await;

    match suggested {
        Ok(Ok(suggestions)) => web::HttpResponse::Ok().json(&AutocompleteResponse { suggestions }),
        Ok(Err(err)) => HttpResponse::InternalServerError().body(err.to_string()),
        Err(err) => HttpResponse::InternalServerError().body(format!("suggest task failed: {err}")),
    }
}

// ---------------------------------------------------------------------------
// Road graph
// ---------------------------------------------------------------------------

const ROADGRAPH_DEFAULT_LIMIT: usize = 10_000;
const ROADGRAPH_MAX_LIMIT: usize = 50_000;

#[derive(Debug, serde::Deserialize)]
pub struct RoadGraphQuery {
    /// `min_lon,min_lat,max_lon,max_lat` (GeoJSON axis order).
    bbox: String,
    /// Include per-edge direction metadata; defaults to true, pass
    /// `directions=false` to omit it.
    directions: Option<bool>,
    /// Merge connected edges into polylines and drop vertices that lie within
    /// [`road_graph::SIMPLIFY_EPSILON`] of the straight chord. Defaults to true;
    /// `simplify=false` returns one raw two-point edge per graph edge.
    simplify: Option<bool>,
    /// Maximum number of raw edges; clamped to `1..=ROADGRAPH_MAX_LIMIT`.
    limit: Option<usize>,
}

/// Parses and validates `min_lon,min_lat,max_lon,max_lat`.
fn parse_bbox(value: &str) -> Result<BBox, String> {
    let parts: Vec<&str> = value.split(',').collect();
    if parts.len() != 4 {
        return Err("bbox must be min_lon,min_lat,max_lon,max_lat".to_string());
    }

    let mut coords = [0.0f64; 4];
    for (i, part) in parts.iter().enumerate() {
        let part = part.trim();
        let value: f64 = part
            .parse()
            .map_err(|_| format!("invalid bbox coordinate '{part}'"))?;
        if !value.is_finite() {
            return Err("bbox coordinates must be finite numbers".to_string());
        }
        coords[i] = value;
    }

    let bbox = BBox {
        min_lon: coords[0],
        min_lat: coords[1],
        max_lon: coords[2],
        max_lat: coords[3],
    };
    if bbox.min_lon < -180.0 || bbox.max_lon > 180.0 || bbox.min_lat < -90.0 || bbox.max_lat > 90.0
    {
        return Err("bbox coordinates out of range".to_string());
    }
    if bbox.min_lon >= bbox.max_lon || bbox.min_lat >= bbox.max_lat {
        return Err("bbox min values must be smaller than max values".to_string());
    }

    Ok(bbox)
}

/// `GET /roadgraph/box` — road graph edges intersecting a bounding box as a
/// GeoJSON FeatureCollection, with endpoint node features.
pub async fn roadgraph_box_handler(
    state: &AppState,
    _: (),
    web::types::Query(query_params): web::types::Query<RoadGraphQuery>,
) -> HttpResponse {
    state.metrics.roadgraph_requests.inc();

    let bbox = match parse_bbox(&query_params.bbox) {
        Ok(bbox) => bbox,
        Err(err) => return HttpResponse::BadRequest().body(err),
    };

    let Some(graph) = state.road_graph.clone() else {
        return HttpResponse::ServiceUnavailable().body("cache has no road graph section");
    };

    let directions = query_params.directions.unwrap_or(true);
    let simplify = query_params.simplify.unwrap_or(true);
    let limit = query_params
        .limit
        .unwrap_or(ROADGRAPH_DEFAULT_LIMIT)
        .clamp(1, ROADGRAPH_MAX_LIMIT);

    let _timer = state.metrics.roadgraph_duration.start_timer();
    let graph_for_query = graph.clone();
    let queried =
        ntex::rt::spawn_blocking(move || graph_for_query.edges_in_bbox(&bbox, limit)).await;

    let (hits, truncated) = match queried {
        Ok(result) => result,
        Err(err) => {
            return HttpResponse::InternalServerError()
                .body(format!("road graph task failed: {err}"));
        }
    };

    state.metrics.roadgraph_edges.observe(hits.len() as f64);
    if truncated {
        state.metrics.roadgraph_truncated.inc();
    }

    let mut features: Vec<serde_json::Value> = Vec::with_capacity(hits.len() * 2);
    // Every vertex of a returned edge (or of a simplified chain) is included,
    // deduplicated and ordered at the end.
    let mut node_ids: BTreeSet<u32> = BTreeSet::new();

    if simplify {
        for chain in road_graph::simplify_hits(&hits) {
            let coordinates: Vec<[f64; 2]> =
                chain.coords.iter().map(|&(lon, lat)| [lon, lat]).collect();
            features.push(serde_json::json!({
                "type": "Feature",
                "geometry": {"type": "LineString", "coordinates": coordinates},
                "properties": edge_properties(&graph, &chain.edge, directions),
            }));
            for pos in chain.positions {
                node_ids.insert(pos);
            }
        }
    } else {
        for hit in &hits {
            features.push(serde_json::json!({
                "type": "Feature",
                "geometry": {
                    "type": "LineString",
                    "coordinates": [[hit.from.0, hit.from.1], [hit.to.0, hit.to.1]],
                },
                "properties": edge_properties(&graph, &hit.edge, directions),
            }));
            node_ids.insert(hit.edge.from_pos);
            node_ids.insert(hit.edge.to_pos);
        }
    }

    for id in node_ids {
        if let Some((lon, lat)) = graph.coord(id) {
            features.push(serde_json::json!({
                "type": "Feature",
                "geometry": {"type": "Point", "coordinates": [lon, lat]},
                "properties": {"id": id},
            }));
        }
    }

    let body = serde_json::json!({
        "type": "FeatureCollection",
        "features": features,
        "truncated": truncated,
    });
    HttpResponse::Ok().json(&body)
}

/// GeoJSON properties of one edge (or simplified chain).
fn edge_properties(
    graph: &RoadGraph,
    edge: &road_graph::GraphEdge,
    directions: bool,
) -> serde_json::Map<String, serde_json::Value> {
    let mut properties = serde_json::Map::new();
    properties.insert("from".to_string(), serde_json::json!(edge.from_pos));
    properties.insert("to".to_string(), serde_json::json!(edge.to_pos));

    let name = graph.string(edge.name_id);
    if !name.is_empty() {
        properties.insert("name".to_string(), serde_json::json!(name));
    }
    let street = graph.string(edge.street_id);
    if !street.is_empty() {
        properties.insert("street".to_string(), serde_json::json!(street));
    }
    properties.insert(
        "class".to_string(),
        serde_json::json!(road_graph::class_name(edge.class)),
    );
    if directions {
        properties.insert(
            "direction".to_string(),
            serde_json::json!(road_graph::direction_name(edge.oneway)),
        );
    }
    properties
}

// ---------------------------------------------------------------------------
// Reverse geocoding points
// ---------------------------------------------------------------------------

const POINTS_DEFAULT_RADIUS: f64 = 0.01;
const POINTS_MAX_RADIUS: f64 = 1.0;
const POINTS_DEFAULT_LIMIT: usize = 10_000;
const POINTS_MAX_LIMIT: usize = 50_000;

#[derive(Debug, serde::Deserialize)]
pub struct PointsQuery {
    lat: f64,
    lon: f64,
    /// Search radius in degrees; defaults to `0.01` (the default
    /// `--search-radius`) and is clamped to [`POINTS_MAX_RADIUS`].
    radius: Option<f64>,
    /// Maximum number of points; clamped to `1..=POINTS_MAX_LIMIT`.
    limit: Option<usize>,
    /// Comma-separated object kinds to include: `building`, `road`, `area`
    /// (aliases `b`/`r`/`a`). Absent or empty means all kinds; unknown values
    /// are ignored.
    kind: Option<String>,
}

/// Validated parameters of a `GET /rgeocode/points` request.
struct PointsRequest {
    lat: f64,
    lon: f64,
    radius: f64,
    limit: usize,
    filter: GeocodeKindFilter,
}

/// Validate a parsed points query; the error string is the 400 body.
fn validate_points_query(query: PointsQuery) -> Result<PointsRequest, &'static str> {
    if !query.lat.is_finite() || !(-90.0..=90.0).contains(&query.lat) {
        return Err("latitude out of range");
    }
    if !query.lon.is_finite() || !(-180.0..=180.0).contains(&query.lon) {
        return Err("longitude out of range");
    }

    let radius = query.radius.unwrap_or(POINTS_DEFAULT_RADIUS);
    if !radius.is_finite() || radius <= 0.0 {
        return Err("radius must be positive");
    }

    let limit = query
        .limit
        .unwrap_or(POINTS_DEFAULT_LIMIT)
        .clamp(1, POINTS_MAX_LIMIT);

    // An absent or empty kind list means all kinds, matching the Go server.
    let filter = match query.kind.as_deref() {
        Some(kind) if !kind.trim().is_empty() => GeocodeKindFilter::from(kind),
        _ => GeocodeKindFilter::default(),
    };

    Ok(PointsRequest {
        lat: query.lat,
        lon: query.lon,
        radius: radius.min(POINTS_MAX_RADIUS),
        limit,
        filter,
    })
}

/// `GET /rgeocode/points` — every cached point within a radius of a center as a
/// GeoJSON FeatureCollection, ordered nearest first, with the total number of
/// matches and a truncation flag.
pub async fn rgeocode_points_handler(
    state: &AppState,
    _: (),
    web::types::Query(query_params): web::types::Query<PointsQuery>,
) -> HttpResponse {
    state.metrics.points_requests.inc();

    let request = match validate_points_query(query_params) {
        Ok(request) => request,
        Err(message) => return HttpResponse::BadRequest().body(message),
    };

    let geocoder = state.geocoder.clone();
    let _timer = state.metrics.points_duration.start_timer();
    let listed = ntex::rt::spawn_blocking(move || {
        geocoder.points_in_radius(
            request.lat,
            request.lon,
            request.radius,
            request.limit,
            &request.filter,
        )
    })
    .await;

    let listed = match listed {
        Ok(listed) => listed,
        Err(err) => {
            return HttpResponse::InternalServerError().body(format!("points task failed: {err}"));
        }
    };

    state
        .metrics
        .points_returned
        .observe(listed.points.len() as f64);
    let truncated = listed.total > listed.points.len();
    if truncated {
        state.metrics.points_truncated.inc();
    }

    let features: Vec<serde_json::Value> = listed
        .points
        .iter()
        .map(|point| {
            serde_json::json!({
                "type": "Feature",
                "geometry": {"type": "Point", "coordinates": [point.lon, point.lat]},
                "properties": {
                    "name": point.info.name,
                    "street": point.info.street,
                    "house_number": point.info.house_number,
                    "city": point.info.city,
                    "region": point.info.region,
                    "country": point.info.country,
                    "weight": point.info.weight,
                    "geo_type": point.kind.to_string(),
                },
            })
        })
        .collect();

    let body = serde_json::json!({
        "type": "FeatureCollection",
        "features": features,
        "truncated": truncated,
        "total": listed.total,
    });
    HttpResponse::Ok().json(&body)
}

/// The self-contained browser demo page for the forward geocoding API, shared
/// with the Go server.
///
/// This embeds `server_rs/web/fgeocode-demo.html`, a synced copy of the shared
/// `web/fgeocode-demo.html`: the file must live inside this crate because the
/// Docker build context is `server_rs/` (plain `docker build .`) and BuildKit
/// refuses to follow symlinks that leave the context. The
/// `demo_page_copy_matches_shared_page` test keeps the copy identical.
///
/// Compiled in only with the non-default `demo-page` feature, so a default
/// build neither embeds the page nor depends on the copied file.
#[cfg(feature = "demo-page")]
const FGEODEMO_HTML: &str = include_str!("../web/fgeocode-demo.html");

/// `GET /fgeocode/demo`: a static page that drives `/fgeocode/search` from the
/// browser. It is served even while the index is building or after a failed
/// build, so the page itself can surface that 503 reason.
///
/// Requires the non-default `demo-page` Cargo feature.
#[cfg(feature = "demo-page")]
pub async fn fgeocode_demo_handle() -> HttpResponse {
    HttpResponse::Ok()
        .content_type("text/html; charset=utf-8")
        .body(FGEODEMO_HTML)
}

/// The self-contained browser demo page for the road graph API, shared asset
/// mirrored from `web/roadgraph-demo.html` (same Docker build context reason as
/// the forward geocoding page). The page pulls Leaflet and OSM tiles from the
/// network at runtime.
///
/// Compiled in only with the non-default `demo-page` feature.
#[cfg(feature = "demo-page")]
const ROADGRAPH_DEMO_HTML: &str = include_str!("../web/roadgraph-demo.html");

/// `GET /roadgraph/demo`: a static page that drives `/roadgraph/box` from the
/// browser. It is served even when the cache has no road graph section, so the
/// page itself can surface that 503 reason.
///
/// Requires the non-default `demo-page` Cargo feature.
#[cfg(feature = "demo-page")]
pub async fn roadgraph_demo_handle() -> HttpResponse {
    HttpResponse::Ok()
        .content_type("text/html; charset=utf-8")
        .body(ROADGRAPH_DEMO_HTML)
}

/// The self-contained browser demo page for the reverse geocoding points
/// endpoint, shared asset mirrored from `web/rgeocode-demo.html` (same Docker
/// build context reason as the other pages). The page pulls Leaflet and OSM
/// tiles from the network at runtime.
///
/// Compiled in only with the non-default `demo-page` feature.
#[cfg(feature = "demo-page")]
const RGEODEMO_HTML: &str = include_str!("../web/rgeocode-demo.html");

/// `GET /rgeocode/demo`: a static page that drives `/rgeocode/points` from the
/// browser. It is a static asset, so it is served regardless of the cache
/// contents.
///
/// Requires the non-default `demo-page` Cargo feature.
#[cfg(feature = "demo-page")]
pub async fn rgeocode_demo_handle() -> HttpResponse {
    HttpResponse::Ok()
        .content_type("text/html; charset=utf-8")
        .body(RGEODEMO_HTML)
}

// The demo routes are the only thing this module tests, so the whole module is
// gated with them; otherwise its imports would be unused in default builds.
#[cfg(all(test, feature = "demo-page"))]
mod tests {
    use super::*;
    use ntex::http::StatusCode;
    use ntex::web::{test, App};

    #[ntex::test]
    async fn fgeocode_demo_serves_html_page() {
        let app = test::init_service(
            App::new().route("/fgeocode/demo", web::get().to(fgeocode_demo_handle)),
        )
        .await;

        let req = test::TestRequest::get().uri("/fgeocode/demo").to_request();
        let resp = test::call_service(&app, req).await;

        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(
            resp.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|value| value.to_str().ok()),
            Some("text/html; charset=utf-8")
        );

        let body = test::read_body(resp).await;
        let html = std::str::from_utf8(&body).expect("demo page is valid UTF-8");
        assert!(html.contains("id=\"q\""), "search input missing");
        assert!(html.contains("/fgeocode/search"), "search endpoint missing");
    }

    #[ntex::test]
    async fn roadgraph_demo_serves_html_page() {
        let app = test::init_service(
            App::new().route("/roadgraph/demo", web::get().to(roadgraph_demo_handle)),
        )
        .await;

        let req = test::TestRequest::get().uri("/roadgraph/demo").to_request();
        let resp = test::call_service(&app, req).await;

        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(
            resp.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|value| value.to_str().ok()),
            Some("text/html; charset=utf-8")
        );

        let body = test::read_body(resp).await;
        let html = std::str::from_utf8(&body).expect("demo page is valid UTF-8");
        assert!(html.contains("id=\"min-lon\""), "bbox inputs missing");
        assert!(
            html.contains("/roadgraph/box"),
            "road graph endpoint missing"
        );
        assert!(html.contains("leaflet"), "leaflet assets missing");
    }

    #[ntex::test]
    async fn rgeocode_demo_serves_html_page() {
        let app = test::init_service(
            App::new().route("/rgeocode/demo", web::get().to(rgeocode_demo_handle)),
        )
        .await;

        let req = test::TestRequest::get().uri("/rgeocode/demo").to_request();
        let resp = test::call_service(&app, req).await;

        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(
            resp.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|value| value.to_str().ok()),
            Some("text/html; charset=utf-8")
        );

        let body = test::read_body(resp).await;
        let html = std::str::from_utf8(&body).expect("demo page is valid UTF-8");
        assert!(html.contains("id=\"radius\""), "radius input missing");
        assert!(html.contains("/rgeocode/points"), "points endpoint missing");
        assert!(html.contains("leaflet"), "leaflet assets missing");
    }
}

/// Guards `server_rs/web/*.html` against drifting from the shared pages in
/// `web/`. Deliberately not behind `demo-page`, so it runs in the
/// default-feature CI build and fails as soon as the two copies differ.
#[cfg(test)]
mod demo_asset_sync {
    #[test]
    fn fgeocode_demo_page_copy_matches_shared_page() {
        assert_eq!(
            include_str!("../web/fgeocode-demo.html"),
            include_str!("../../web/fgeocode-demo.html"),
            "server_rs/web/fgeocode-demo.html is out of sync with web/fgeocode-demo.html; copy the shared page over"
        );
    }

    #[test]
    fn roadgraph_demo_page_copy_matches_shared_page() {
        assert_eq!(
            include_str!("../web/roadgraph-demo.html"),
            include_str!("../../web/roadgraph-demo.html"),
            "server_rs/web/roadgraph-demo.html is out of sync with web/roadgraph-demo.html; copy the shared page over"
        );
    }

    #[test]
    fn rgeocode_demo_page_copy_matches_shared_page() {
        assert_eq!(
            include_str!("../web/rgeocode-demo.html"),
            include_str!("../../web/rgeocode-demo.html"),
            "server_rs/web/rgeocode-demo.html is out of sync with web/rgeocode-demo.html; copy the shared page over"
        );
    }
}

#[cfg(test)]
mod roadgraph_query_tests {
    use super::*;

    #[test]
    fn parses_valid_bbox() {
        let bbox = parse_bbox("-0.13, 51.50, -0.12, 51.51").expect("valid bbox");
        assert_eq!(bbox.min_lon, -0.13);
        assert_eq!(bbox.min_lat, 51.50);
        assert_eq!(bbox.max_lon, -0.12);
        assert_eq!(bbox.max_lat, 51.51);
    }

    #[test]
    fn rejects_invalid_bboxes() {
        for value in [
            "",
            "1,2,3",
            "1,2,3,4,5",
            "a,2,3,4",
            "nan,0,1,1",
            "inf,0,1,1",
            "-200,0,1,1",
            "0,0,181,1",
            "0,0,0,1",
            "0,1,1,1",
        ] {
            assert!(
                parse_bbox(value).is_err(),
                "expected {value:?} to be rejected"
            );
        }
    }

    #[test]
    fn roadgraph_query_parses_simplify() {
        let query: RoadGraphQuery = serde_json::from_str(r#"{"bbox":"0,0,1,1"}"#).expect("query");
        assert_eq!(query.simplify, None);
        assert!(query.simplify.unwrap_or(true), "simplify defaults to true");

        let query: RoadGraphQuery =
            serde_json::from_str(r#"{"bbox":"0,0,1,1","simplify":false}"#).expect("query");
        assert_eq!(query.simplify, Some(false));
    }

    #[test]
    fn roadgraph_query_parses_directions() {
        let query: RoadGraphQuery = serde_json::from_str(r#"{"bbox":"0,0,1,1"}"#).expect("query");
        assert_eq!(query.directions, None);
        assert!(
            query.directions.unwrap_or(true),
            "directions defaults to true"
        );

        let query: RoadGraphQuery =
            serde_json::from_str(r#"{"bbox":"0,0,1,1","directions":false}"#).expect("query");
        assert_eq!(query.directions, Some(false));
    }
}

#[cfg(test)]
mod cache_date_tests {
    use super::*;
    use crate::test_cache::{build_cache, open_cache, point_payload};
    use ntex::http::StatusCode;
    use ntex::web::{test, App};

    /// App state over a synthetic cache; `test_cache::build_cache` writes the
    /// `2024-01-01T00:00:00Z` timestamp the middleware must advertise.
    fn test_state() -> AppState {
        let strings = [""];
        let points = [(0.0, 0.0, point_payload(0, 0, 0, 0, 0, 10, 1))];
        let geocoder =
            Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01).expect("load");

        AppState {
            geocoder: Arc::new(geocoder),
            geo_pool: test_geo_pool(),
            forward_geocoder: Arc::new(OnceLock::new()),
            road_graph: None,
            metrics: Metrics::new(300).expect("metrics"),
        }
    }

    /// Serves `/metrics` through `middleware` and returns the response status
    /// and the `X-Cache-Date` header.
    async fn served_cache_date(middleware: DefaultHeaders) -> (StatusCode, Option<String>) {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new()
                .middleware(middleware)
                .route("/metrics", web::get().to_with_state(metrics_handler)),
        )
        .await;

        let req = test::TestRequest::get().uri("/metrics").to_request();
        let resp = test::call_service(&app, req).await;
        (
            resp.status(),
            resp.headers()
                .get(CACHE_DATE_HEADER)
                .map(|value| value.to_str().expect("ascii header value").to_owned()),
        )
    }

    #[ntex::test]
    async fn advertises_the_cache_generation_date() {
        let state = test_state();
        let (status, date) =
            served_cache_date(cache_date_headers(&state.geocoder.cache.date_created)).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(date.as_deref(), Some("2024-01-01T00:00:00Z"));
    }

    #[ntex::test]
    async fn normalizes_a_numeric_offset_to_utc() {
        let (status, date) =
            served_cache_date(cache_date_headers("2026-10-16T17:58:03+04:00")).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(date.as_deref(), Some("2026-10-16T13:58:03Z"));
    }

    #[ntex::test]
    async fn normalizes_an_offset_across_a_date_boundary() {
        let (status, date) =
            served_cache_date(cache_date_headers("2026-10-16T02:30:00+04:00")).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(date.as_deref(), Some("2026-10-15T22:30:00Z"));
    }

    #[ntex::test]
    async fn omits_the_header_without_a_date() {
        let (status, date) = served_cache_date(cache_date_headers("")).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(date, None);
    }

    #[ntex::test]
    async fn omits_a_date_that_is_not_rfc3339() {
        let (status, date) = served_cache_date(cache_date_headers("not-a-date")).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(date, None);
    }

    #[ntex::test]
    async fn omits_a_date_that_is_not_a_header_value() {
        let (status, date) = served_cache_date(cache_date_headers("bad\nvalue")).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(date, None);
    }
}

#[cfg(test)]
mod points_tests {
    use super::*;
    use crate::forward_geocoder::GeoObjectKind;
    use crate::test_cache::{build_cache, open_cache, point_payload};
    use ntex::http::StatusCode;
    use ntex::web::{test, App};

    /// App state over a synthetic cache with two points near the origin (a
    /// building and a road) and one far away.
    fn test_state() -> AppState {
        let strings = ["", "Main", "7", "Town"];
        let points = [
            (0.001, 0.001, point_payload(0, 1, 2, 3, 0, 10, 1)),
            (0.005, 0.0, point_payload(0, 1, 0, 3, 0, 5, 2)),
            (10.0, 10.0, point_payload(0, 0, 0, 0, 0, 10, 1)),
        ];
        let geocoder =
            Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01).expect("load");

        AppState {
            geocoder: Arc::new(geocoder),
            geo_pool: test_geo_pool(),
            forward_geocoder: Arc::new(OnceLock::new()),
            road_graph: None,
            metrics: Metrics::new(300).expect("metrics"),
        }
    }

    async fn get(uri: &str) -> (StatusCode, String) {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new().route(
                "/rgeocode/points",
                web::get().to_with_state(rgeocode_points_handler),
            ),
        )
        .await;

        let req = test::TestRequest::get().uri(uri).to_request();
        let resp = test::call_service(&app, req).await;
        let status = resp.status();
        let body = test::read_body(resp).await;
        (status, String::from_utf8_lossy(&body).into_owned())
    }

    #[ntex::test]
    async fn serves_geojson_feature_collection() {
        let (status, body) = get("/rgeocode/points?lat=0&lon=0&radius=0.01").await;
        assert_eq!(status, StatusCode::OK);

        let json: serde_json::Value = serde_json::from_str(&body).expect("valid json");
        assert_eq!(json["type"], "FeatureCollection");
        assert_eq!(json["total"], 2);
        assert_eq!(json["truncated"], false);

        let features = json["features"].as_array().expect("features");
        assert_eq!(features.len(), 2);
        assert_eq!(
            features[0]["geometry"]["coordinates"],
            serde_json::json!([0.001, 0.001]),
            "coordinates are lon,lat"
        );
        assert_eq!(features[0]["properties"]["street"], "Main");
        assert_eq!(features[0]["properties"]["house_number"], "7");
        assert_eq!(features[0]["properties"]["city"], "Town");
        assert_eq!(features[0]["properties"]["geo_type"], "building");
        assert_eq!(features[0]["properties"]["weight"], 10);
        assert_eq!(features[1]["properties"]["geo_type"], "road");
    }

    #[ntex::test]
    async fn applies_limit_and_kind() {
        let (_, body) = get("/rgeocode/points?lat=0&lon=0&radius=0.01&limit=1").await;
        let json: serde_json::Value = serde_json::from_str(&body).expect("valid json");
        assert_eq!(json["truncated"], true);
        assert_eq!(json["total"], 2);
        assert_eq!(json["features"].as_array().expect("features").len(), 1);

        let (_, body) = get("/rgeocode/points?lat=0&lon=0&radius=0.01&kind=road").await;
        let json: serde_json::Value = serde_json::from_str(&body).expect("valid json");
        assert_eq!(json["total"], 1);
        assert_eq!(json["features"][0]["properties"]["geo_type"], "road");
    }

    #[ntex::test]
    async fn rejects_invalid_parameters() {
        for uri in [
            "/rgeocode/points",
            "/rgeocode/points?lon=0",
            "/rgeocode/points?lat=0",
            "/rgeocode/points?lat=x&lon=0",
            "/rgeocode/points?lat=91&lon=0",
            "/rgeocode/points?lat=0&lon=181",
            "/rgeocode/points?lat=nan&lon=0",
            "/rgeocode/points?lat=0&lon=0&radius=0",
            "/rgeocode/points?lat=0&lon=0&radius=-1",
            "/rgeocode/points?lat=0&lon=0&radius=nan",
        ] {
            let (status, _) = get(uri).await;
            assert_eq!(status, StatusCode::BAD_REQUEST, "expected 400 for {uri}");
        }
    }

    #[test]
    fn clamps_radius_and_limit() {
        let request = validate_points_query(PointsQuery {
            lat: 0.0,
            lon: 0.0,
            radius: Some(5.0),
            limit: Some(0),
            kind: None,
        })
        .expect("valid query");
        assert_eq!(request.radius, POINTS_MAX_RADIUS);
        assert_eq!(request.limit, 1);

        let request = validate_points_query(PointsQuery {
            lat: 0.0,
            lon: 0.0,
            radius: None,
            limit: Some(usize::MAX),
            kind: Some(String::new()),
        })
        .expect("valid query");
        assert_eq!(request.radius, POINTS_DEFAULT_RADIUS);
        assert_eq!(request.limit, POINTS_MAX_LIMIT);
        // An empty kind parameter means all kinds, matching the Go server.
        assert!(request.filter.matches(GeoObjectKind::Building));
        assert!(request.filter.matches(GeoObjectKind::Zone));
    }

    #[test]
    fn parses_kind_aliases() {
        let request = validate_points_query(PointsQuery {
            lat: 0.0,
            lon: 0.0,
            radius: None,
            limit: None,
            kind: Some("b,road".to_string()),
        })
        .expect("valid query");
        assert!(request.filter.matches(GeoObjectKind::Building));
        assert!(request.filter.matches(GeoObjectKind::Road));
        assert!(!request.filter.matches(GeoObjectKind::Area));
    }
}

#[cfg(test)]
mod multiaddress_chunk_tests {
    use super::*;

    fn pool(threads: usize) -> Arc<ThreadPool> {
        Arc::new(
            rayon::ThreadPoolBuilder::new()
                .num_threads(threads)
                .build()
                .expect("test pool"),
        )
    }

    /// Collects the chunks of one batch request, tagging every chunk it runs.
    fn run_batch(
        pool: Arc<ThreadPool>,
        tag: char,
        chunks: usize,
        log: Arc<Mutex<Vec<(char, usize)>>>,
    ) -> impl std::future::Future<Output = Vec<(char, usize)>> {
        let items: Vec<usize> = (0..chunks).collect();
        chunk_results(pool, items, 1, move |chunk: Vec<usize>, _| {
            let index = chunk[0];
            log.lock().expect("log").push((tag, index));
            (tag, index)
        })
        .collect()
    }

    /// Two concurrent batch requests must take turns on a single-thread pool:
    /// the second request's first chunk has to run before the first request's
    /// last chunk. A whole-batch job (the pre-chunking implementation) would
    /// run all of `a` before any of `b`.
    #[ntex::test]
    async fn concurrent_batches_interleave_chunks() {
        let log = Arc::new(Mutex::new(Vec::new()));
        // Both requests must share the one-thread pool; separate pools would
        // not test interleaving at all and made the assertion timing-flaky.
        let pool = pool(1);
        let (a, b) = futures::future::join(
            run_batch(pool.clone(), 'a', 6, log.clone()),
            run_batch(pool, 'b', 6, log.clone()),
        )
        .await;

        assert_eq!(a.len(), 6);
        assert_eq!(b.len(), 6);

        let log = log.lock().expect("log").clone();
        let b_first = log
            .iter()
            .position(|entry| *entry == ('b', 0))
            .expect("second request never ran");
        let a_last = log
            .iter()
            .position(|entry| *entry == ('a', 5))
            .expect("first request never finished");
        assert!(b_first < a_last, "second request starved: {log:?}");

        for tag in ['a', 'b'] {
            let order: Vec<usize> = log
                .iter()
                .filter(|(entry_tag, _)| *entry_tag == tag)
                .map(|(_, index)| *index)
                .collect();
            assert_eq!(order, (0..6).collect::<Vec<_>>(), "{tag} order changed");
        }
    }

    /// Chunks cover the input in order with a short last chunk.
    #[ntex::test]
    async fn chunks_cover_items_in_order() {
        let chunks: Vec<Vec<u32>> = chunk_results(pool(1), (0..13).collect(), 5, |chunk, _| chunk)
            .collect()
            .await;
        assert_eq!(
            chunks,
            vec![vec![0, 1, 2, 3, 4], vec![5, 6, 7, 8, 9], vec![10, 11, 12]]
        );
    }

    #[ntex::test]
    async fn empty_input_runs_no_chunk() {
        let chunks: Vec<Vec<u32>> = chunk_results(pool(1), Vec::new(), 5, |chunk, _| chunk)
            .collect()
            .await;
        assert!(chunks.is_empty());
    }

    fn collect_body(
        chunks: Vec<Result<Vec<u8>, serde_json::Error>>,
    ) -> Vec<Result<Bytes, serde_json::Error>> {
        futures::executor::block_on(json_array(futures::stream::iter(chunks)).collect::<Vec<_>>())
    }

    #[test]
    fn json_array_brackets_and_joins_chunks() {
        let body = collect_body(vec![Ok(b"[1]".to_vec()), Ok(b"[2]".to_vec())]);
        let bytes: Vec<u8> = body
            .into_iter()
            .flat_map(|item| item.expect("no error"))
            .collect();
        assert_eq!(bytes, b"[[1],[2]]");
    }

    #[test]
    fn json_array_is_empty_for_no_chunks() {
        let body = collect_body(Vec::new());
        let bytes: Vec<u8> = body
            .into_iter()
            .flat_map(|item| item.expect("no error"))
            .collect();
        assert_eq!(bytes, b"[]");
    }

    #[test]
    fn json_array_propagates_errors() {
        let error = serde_json::from_str::<u8>("x").expect_err("invalid");
        let body = collect_body(vec![Ok(b"[1]".to_vec()), Err(error)]);
        assert_eq!(body.len(), 3, "opening bracket, first chunk, error");
        assert!(body[0].is_ok());
        assert!(body[1].is_ok());
        assert!(body[2].is_err());
    }
}

#[cfg(test)]
mod multi_batch_metrics_tests {
    use super::*;
    use crate::test_cache::{build_cache, open_cache, point_payload};
    use ntex::http::StatusCode;
    use ntex::web::{test, App};

    fn test_state() -> AppState {
        let strings = [""];
        let points = [(0.0, 0.0, point_payload(0, 0, 0, 0, 0, 10, 1))];
        let geocoder =
            Geocoder::load(open_cache(&build_cache(&points, &strings, &[])), 0.01).expect("load");

        AppState {
            geocoder: Arc::new(geocoder),
            geo_pool: test_geo_pool(),
            forward_geocoder: Arc::new(OnceLock::new()),
            road_graph: None,
            metrics: Metrics::new(300).expect("metrics"),
        }
    }

    #[ntex::test]
    async fn records_multiaddress_batch_metrics() {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new()
                .route(
                    "/rgeocode/multiaddress",
                    web::post().to_with_state(rgeocode_multi_handler),
                )
                .route("/metrics", web::get().to_with_state(metrics_handler)),
        )
        .await;

        let req = test::TestRequest::post()
            .uri("/rgeocode/multiaddress")
            .header(header::CONTENT_TYPE, "application/json")
            .payload("[[0,0],[0,0],[0,0]]")
            .to_request();
        let resp = test::call_service(&app, req).await;
        assert_eq!(resp.status(), StatusCode::OK);
        // The response body is streamed chunk by chunk: the lookups (and the
        // chunk-wait observation) only happen while it is consumed.
        let results: Vec<serde_json::Value> =
            serde_json::from_slice(&test::read_body(resp).await).expect("JSON array");
        assert_eq!(results.len(), 3);

        let req = test::TestRequest::get().uri("/metrics").to_request();
        let resp = test::call_service(&app, req).await;
        let body = test::read_body(resp).await;
        let body = std::str::from_utf8(&body).expect("metrics are UTF-8");

        assert!(
            body.contains("rgeocode_multiaddress_batch_size_max 3"),
            "batch max gauge missing: {body}"
        );
        assert!(
            body.contains("rgeocode_multiaddress_batch_size_count 1"),
            "batch histogram count missing: {body}"
        );
        assert!(
            body.contains("rgeocode_multiaddress_batch_size_sum 3"),
            "batch histogram sum missing: {body}"
        );
        assert!(
            body.contains("rgeocode_multiaddress_chunk_wait_seconds_count 1"),
            "chunk wait histogram missing: {body}"
        );
    }

    /// The three points are resolved in one chunk, so one wait sample is taken;
    /// a longer batch must keep working across chunk boundaries and preserve
    /// input order.
    #[ntex::test]
    async fn returns_every_point_across_chunk_boundaries() {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new().route(
                "/rgeocode/multiaddress",
                web::post().to_with_state(rgeocode_multi_handler),
            ),
        )
        .await;

        let count = MULTIADDRESS_CHUNK * 2 + 3;
        let payload = format!("[{}]", vec!["[0,0]"; count].join(","));
        let req = test::TestRequest::post()
            .uri("/rgeocode/multiaddress")
            .payload(payload)
            .to_request();
        let resp = test::call_service(&app, req).await;
        assert_eq!(resp.status(), StatusCode::OK);

        let body = test::read_body(resp).await;
        let results: Vec<serde_json::Value> =
            serde_json::from_slice(&body).expect("response is a JSON array");
        assert_eq!(results.len(), count, "every input point is answered");
        assert!(
            results
                .iter()
                .all(|result| result["weight"] == 10 && result["name"] == ""),
            "unexpected answers: {results:?}"
        );
    }

    #[ntex::test]
    async fn rejects_malformed_json() {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new().route(
                "/rgeocode/multiaddress",
                web::post().to_with_state(rgeocode_multi_handler),
            ),
        )
        .await;

        let req = test::TestRequest::post()
            .uri("/rgeocode/multiaddress")
            .payload("[[0,0]")
            .to_request();
        let resp = test::call_service(&app, req).await;
        assert_eq!(resp.status(), StatusCode::BAD_REQUEST);
    }

    /// The body is read as raw bytes, so the `PayloadConfig` limit (set from
    /// `--max-request-size` in `main`) is what caps it.
    #[ntex::test]
    async fn rejects_bodies_over_the_payload_limit() {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new()
                .with_config(
                    web::WebAppConfig::default().set_value(web::types::PayloadConfig::new(8)),
                )
                .route(
                    "/rgeocode/multiaddress",
                    web::post().to_with_state(rgeocode_multi_handler),
                ),
        )
        .await;

        let req = test::TestRequest::post()
            .uri("/rgeocode/multiaddress")
            .payload("[[0,0],[0,0]]")
            .to_request();
        let resp = test::call_service(&app, req).await;
        assert_eq!(resp.status(), StatusCode::PAYLOAD_TOO_LARGE);
    }

    #[ntex::test]
    async fn empty_batch_is_an_empty_array() {
        let app = test::init_service_st(
            test_state(),
            App::<AppState>::new().route(
                "/rgeocode/multiaddress",
                web::post().to_with_state(rgeocode_multi_handler),
            ),
        )
        .await;

        let req = test::TestRequest::post()
            .uri("/rgeocode/multiaddress")
            .payload("[]")
            .to_request();
        let resp = test::call_service(&app, req).await;
        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(test::read_body(resp).await.as_ref(), b"[]");
    }

    /// The streamed body must be byte-identical to one `serde_json::to_vec` of
    /// the same answers: chunking must not change order or formatting.
    #[ntex::test]
    async fn streamed_body_matches_serialized_answers() {
        let state = test_state();
        let mut points = vec![[0.0, 0.0]; MULTIADDRESS_CHUNK + 7];
        points.push([10.0, 10.0]);

        let expected: Vec<Info> = points
            .iter()
            .map(|[lat, lon]| state.geocoder.find(*lat, *lon).unwrap_or_else(empty_info))
            .collect();
        let expected = serde_json::to_vec(&expected).expect("serialize answers");

        let mut body = Vec::new();
        let mut stream = std::pin::pin!(serialize_results(
            state.geo_pool.clone(),
            state.geocoder.clone(),
            state.metrics.clone(),
            points,
        ));
        while let Some(chunk) = stream.next().await {
            body.extend_from_slice(&chunk.expect("no serialization error"));
        }

        assert_eq!(body, expected);
    }
}

#[cfg(test)]
mod windowed_max_tests {
    use super::WindowedMax;

    #[test]
    fn keeps_the_max_within_the_window() {
        let window = WindowedMax::new(10);
        window.observe_at(1, 5);
        window.observe_at(1, 7);
        window.observe_at(2, 3);
        assert_eq!(
            window.max_at(2),
            7,
            "same-second samples keep the larger value"
        );
        assert_eq!(window.max_at(3), 7);
    }

    #[test]
    fn expires_observations_older_than_the_window() {
        let window = WindowedMax::new(10);
        window.observe_at(1, 50);

        assert_eq!(window.max_at(1), 50);
        assert_eq!(window.max_at(10), 50, "age 9 is still inside the window");
        assert_eq!(window.max_at(11), 0, "age 10 has expired");

        window.observe_at(11, 4);
        assert_eq!(window.max_at(12), 4);
    }

    #[test]
    fn reusing_a_slot_drops_its_previous_second() {
        let window = WindowedMax::new(10);
        window.observe_at(5, 100);
        window.observe_at(15, 2);

        assert_eq!(window.max_at(15), 2);
    }

    #[test]
    fn a_one_second_window_keeps_only_the_current_second() {
        let window = WindowedMax::new(1);
        window.observe_at(1, 9);
        window.observe_at(1, 3);
        assert_eq!(window.max_at(1), 9);
        assert_eq!(window.max_at(2), 0);
    }
}
