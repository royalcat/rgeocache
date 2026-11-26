use std::path::PathBuf;
use std::sync::{Arc, OnceLock};
use std::thread;

use clap::Parser;
use ntex::http::HttpServiceConfig;
use ntex::io::IoConfig;
use ntex::web::{self, WebAppConfig};
use ntex::SharedCfg;

use rgeocache_server::cache::CacheFile;
use rgeocache_server::{forward_geocoder, geocoder, road_graph, server};

#[derive(Parser, Debug)]
#[command(name = "rgeocache-server")]
struct Args {
    /// Path to the v2 cache file (.rgc)
    #[arg(short, long)]
    points: PathBuf,

    /// Listen address
    #[arg(long, default_value = "0.0.0.0:8080")]
    listen: String,

    /// Search radius in degrees
    #[arg(long, default_value_t = 0.01)]
    search_radius: f64,

    /// Number of HTTP worker threads (default: number of CPU cores)
    #[arg(long)]
    workers: Option<usize>,

    /// Number of threads that resolve `/rgeocode/multiaddress` batches
    ///
    /// Defaults to `--workers` when given, otherwise the number of available
    /// CPUs.
    #[arg(long)]
    geo_threads: Option<usize>,

    /// Maximum request body size in bytes (default: 32 MiB)
    #[arg(long, default_value_t = 64 * 1024 * 1024)]
    max_request_size: usize,

    /// Time window, in seconds, for the multiaddress batch-size maximum metric
    ///
    /// Clamped to `1..=3600`.
    #[arg(long, default_value_t = 300)]
    metrics_window_seconds: u64,

    /// Directory for the forward geocoder index
    ///
    /// The index is reused on restart when it was built from the same cache
    /// (a fingerprint is stored alongside it) and rebuilt otherwise. Without
    /// this flag the index is built in a temporary directory and deleted on
    /// exit.
    #[arg(long)]
    index_dir: Option<PathBuf>,
}

#[ntex::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();

    #[cfg(feature = "tracing")]
    {
        tracing_subscriber::fmt()
            .with_env_filter(tracing_subscriber::EnvFilter::from_default_env())
            .init();
        log::info!("Tracing enabled");
    }

    let args = Args::parse();

    log::info!("Loading v2 cache from: {}", args.points.display());

    let cache = Arc::new(CacheFile::open(
        args.points.to_str().ok_or("invalid path")?,
    )?);

    let geocoder = Arc::new(geocoder::Geocoder::load(cache.clone(), args.search_radius)?);

    // Reverse-geocoding batches run on their own pool: rayon's global pool is
    // used by the forward-index build, and sharing it would let an index build
    // delay request handling (and a backlog delay the build). Default to the
    // configured HTTP worker count so `--workers N` means "this process uses N
    // threads", which is what a container limit is set for.
    let geo_threads = args
        .geo_threads
        .or(args.workers)
        .unwrap_or_else(|| {
            std::thread::available_parallelism()
                .map(|n| n.get())
                .unwrap_or(1)
        })
        .max(1);
    let geo_pool = rayon::ThreadPoolBuilder::new()
        .num_threads(geo_threads)
        .thread_name(|index| format!("rgeocache-geo-{index}"))
        .build()
        .map_err(|err| format!("failed to build the geocoding thread pool: {err}"))?;
    log::info!("Geocoding pool: {geo_threads} threads");

    let road_graph = road_graph::RoadGraph::load(cache.clone())
        .map_err(|err| format!("invalid road graph section: {err}"))?;
    match &road_graph {
        Some(graph) => log::info!(
            "Loaded road graph: {} edges, max half extent {:.6} degrees",
            graph.edge_count(),
            graph.max_half_extent()
        ),
        None => log::info!("Cache has no road graph section; /roadgraph/box will answer 503"),
    }

    let metrics = server::Metrics::new(args.metrics_window_seconds.clamp(1, 3600))?;

    if let Some(dir) = &args.index_dir {
        forward_geocoder::validate_index_dir(dir)
            .map_err(|err| format!("invalid --index-dir {}: {err}", dir.display()))?;
    }

    let forward_geocoder_once = Arc::new(OnceLock::new());

    let index_dir = args.index_dir.clone();
    let forward_geocoder_once_clone = forward_geocoder_once.clone();
    // The forward geocoder resolves each point's country through the same border
    // trees the reverse geocoder uses, so it borrows the already-built geocoder
    // instead of loading them twice.
    let geocoder_for_index = geocoder.clone();
    let metrics_for_index = metrics.clone();
    thread::spawn(move || {
        let started = std::time::Instant::now();
        // Store the failure rather than panicking: a panicking build thread would
        // leave the OnceLock empty, and every /fgeocode/search request would keep
        // answering 503 as if the build were still running, with no error shown.
        let result =
            forward_geocoder::ForwardGeocoder::build(geocoder_for_index, index_dir.as_deref())
                .map(|(geocoder, mode)| {
                    metrics_for_index
                        .fgeocode_index_build_duration
                        .observe(started.elapsed().as_secs_f64());
                    match mode {
                        forward_geocoder::IndexMode::Built => {
                            metrics_for_index.fgeocode_index_built.inc()
                        }
                        forward_geocoder::IndexMode::Reused => {
                            metrics_for_index.fgeocode_index_reused.inc()
                        }
                    }
                    Arc::new(geocoder)
                })
                .map_err(|err| {
                    metrics_for_index
                        .fgeocode_index_build_duration
                        .observe(started.elapsed().as_secs_f64());
                    metrics_for_index.fgeocode_index_failures.inc();
                    log::error!("failed to build forward geocoder index: {err}");
                    err.to_string()
                });
        let _ = forward_geocoder_once_clone.set(result);
    });

    let state = server::AppState {
        geocoder,
        geo_pool: Arc::new(geo_pool),
        forward_geocoder: forward_geocoder_once,
        road_graph: road_graph.map(Arc::new),
        metrics,
    };

    log::info!("Starting server on {}", args.listen);

    let max_request_size = args.max_request_size;
    // ntex 4 reads extractor configuration, such as the JSON body limit, from
    // `WebAppConfig`; keeping it in app state would silently fall back to the
    // 32 KiB default.
    let shared_cfg = SharedCfg::new("rgeocache")
        .add(IoConfig::default())
        .add(HttpServiceConfig::default())
        .add(
            WebAppConfig::default()
                .set_value(ntex::web::types::JsonConfig::default().limit(max_request_size))
                // `/rgeocode/multiaddress` reads its body as raw bytes so
                // deserialization can run on a blocking thread; the extractor
                // caps the body through this config (256 KiB otherwise).
                .set_value(ntex::web::types::PayloadConfig::new(max_request_size)),
        );

    let mut srv = web::server_with_config(
        async move || Ok::<_, std::io::Error>(state.clone()),
        async move |state: &server::AppState| {
            let app = web::App::<server::AppState>::new()
                .middleware(server::cache_date_headers(
                    &state.geocoder.cache.date_created,
                ))
                .route(
                    "/rgeocode/address/{lat}/{lon}",
                    web::get().to_with_state(server::rgeocode_handler),
                )
                .route(
                    "/rgeocode/multiaddress",
                    web::post().to_with_state(server::rgeocode_multi_handler),
                )
                .route(
                    "/rgeocode/points",
                    web::get().to_with_state(server::rgeocode_points_handler),
                )
                .route(
                    "/fgeocode/search",
                    web::get().to_with_state(server::fgeocode_handle),
                )
                .route(
                    "/fgeocode/autocomplete",
                    web::get().to_with_state(server::fgeocode_autocomplete_handle),
                )
                .route(
                    "/roadgraph/box",
                    web::get().to_with_state(server::roadgraph_box_handler),
                );
            // The demo pages are a non-default feature: without them the routes do
            // not exist and the handlers are not compiled in.
            #[cfg(feature = "demo-page")]
            let app = app.route(
                "/fgeocode/demo",
                web::get().to(server::fgeocode_demo_handle),
            );
            #[cfg(feature = "demo-page")]
            let app = app.route(
                "/roadgraph/demo",
                web::get().to(server::roadgraph_demo_handle),
            );
            #[cfg(feature = "demo-page")]
            let app = app.route(
                "/rgeocode/demo",
                web::get().to(server::rgeocode_demo_handle),
            );
            app.route(
                "/metrics",
                web::get().to_with_state(server::metrics_handler),
            )
        },
    );

    if let Some(w) = args.workers {
        srv = srv.workers(w);
    }

    srv.bind(&args.listen, shared_cfg)?.run().await?;

    Ok(())
}
