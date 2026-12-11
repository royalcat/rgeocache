// Package overpass implements both osmrepo.RawRepository and the projected
// osmrepo.Repository on top of an Overpass API interpreter endpoint.
//
// IterAddressNodes reads addressable nodes and IterWays reads the cached road
// network plus addressable building ways. Both streams are classified with the
// shared osmrepo rules before they are yielded, so the generator sees the same
// object kinds it does from a PBF file. Ways are requested with out body geom,
// so each one carries its ordered node ids and its coordinates; NodeCoords
// therefore reports every id as missing.
//
// The projected streams (IterAddressPoints, IterWayFeatures and
// IterRelationFeatures) apply the shared osmrepo projection helpers to those
// raw streams, so generation does not need the adapter. IterZones and
// IterTranslations are the raw streams; the projected interface uses them
// directly. Overpass ways carry their own coordinates, so the generator
// resolves no way node through the transitional NodeResolver.
//
// The queries do not project the tag set in Overpass QL: they still ask for out
// body, so a response carries the full tag set of every object and the records
// are projected in memory from those tags. A node's out body is what carries
// its location (out tags would drop it), and ways need out body geom for their
// geometry, so no geometry-bearing stream can shrink its payload by selecting
// tags alone. The translation stream already asks for out tags, which is all it
// reads.
//
// IterRelations reads the boundary and multipolygon relations the generator
// consumes (addressable buildings, industrial/quarry and protected areas).
// Relation geometry is assembled from the member ways returned by way(r); each
// assembled MultiPolygon is recorded before the relation is yielded, so
// RelationPolygon can serve the native projected stream and any other raw
// consumer. IterTranslations reads,
// when Config.Locale is set, the associatedStreet and route relations that
// carry name translations into osmrepo.NameTranslation pairs. The relation
// scan is replayed on later IterRelations calls instead of reissuing the
// geometry queries; the translation scan is cached separately because it is
// global and expensive.
//
// IterZones reads the admin (admin_level 2/4) and place relations that feed the
// border trees and the zone output. Zone relations are discovered separately
// from the bbox relation query: a bbox filter misses a zone that contains the
// bbox but has no member inside it. The scan samples is_in(lat,lon) over a
// ZoneSampleGrid x ZoneSampleGrid grid of the bbox and also reads place-tagged
// relations from a bbox expanded by ZoneMarginDegrees, then fetches the
// discovered relation ids once with their member ways. Discovery failures fail
// the scan; the one exception is an endpoint that rejects the documented area._
// filter in the is_in query, which is logged and tolerated because the place
// margin query still finds the place-tagged zones. See isUnsupportedAreaSelect
// for the exact detection. The zone scan has its own cache and replays on later
// IterZones calls.
//
// The zone discovery queries assume standard Overpass QL support for
// is_in(lat,lon), the area._ set filter, rel(pivot), out ids and rel(id:...).
// A live instance that deviates is expected to reject the query clearly; this
// package does not probe capabilities separately.
//
// Every response carries an osm3s.timestamp_osm_base snapshot timestamp. A
// single Repository remembers the first non-empty timestamp and rejects a later
// response from a different snapshot, so one run cannot mix data from two
// snapshots. Empty timestamps are ignored.
//
// Each stream is one query over Config.BBox; there is no tiling or pagination
// yet. A large bbox can exceed the instance's time or [maxsize:] budget, in
// which case the endpoint answers with a remark and the query fails. Callers
// covering a whole planet should shard the bbox into smaller regions. The
// translation query deliberately has no bbox: a name translation applies to
// the whole name, and a translation relation whose members lie outside the
// envelope still translates names inside it. The cost is a global relation
// scan, bounded only by the [timeout:] and [maxsize:] budgets. The public
// Overpass instances are rate-limited; Config.URL is required and the CLI, not
// this package, owns endpoint selection.
package overpass

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
)

// Defaults applied by New when a Config field is zero or negative.
const (
	DefaultTimeout      = 5 * time.Minute
	DefaultQueryTimeout = 180 * time.Second
	DefaultUserAgent    = "rgeocache/1.0 (+https://github.com/royalcat/rgeocache)"
	DefaultMaxRetries   = 3
	DefaultRetryDelay   = time.Second

	// DefaultZoneSampleGrid is the is_in sample grid (per axis) used to
	// discover admin and place zones when Config.ZoneSampleGrid is zero or
	// negative.
	DefaultZoneSampleGrid = 3
	// MaxZoneSampleGrid caps Config.ZoneSampleGrid.
	MaxZoneSampleGrid = 5
	// DefaultZoneMarginDegrees expands the place-relation discovery bbox when
	// Config.ZoneMarginDegrees is zero.
	DefaultZoneMarginDegrees = 0.5
	// MaxZoneMarginDegrees caps Config.ZoneMarginDegrees.
	MaxZoneMarginDegrees = 5.0
)

const (
	// maxErrorBody is how much of an HTTP error body is kept in an error
	// message.
	maxErrorBody = 512
	// maxRetryDelay caps the exponential backoff between retries.
	maxRetryDelay = 30 * time.Second
)

// Config configures an Overpass repository.
type Config struct {
	// URL is the absolute http(s) Overpass interpreter endpoint. It is
	// required: the public instances are rate-limited, so endpoint selection
	// belongs to the caller.
	URL string
	// Headers are sent with every request, for example Authorization for a
	// commercial or self-hosted instance. They may override the default
	// Content-Type, Accept and User-Agent headers.
	Headers map[string]string
	// BBox is the required geographic envelope to read.
	BBox orb.Bound
	// Timeout bounds one HTTP request. Zero or negative selects DefaultTimeout.
	Timeout time.Duration
	// QueryTimeout is the Overpass QL [timeout:] budget. Zero or negative
	// selects DefaultQueryTimeout.
	QueryTimeout time.Duration
	// MaxSize is the Overpass QL [maxsize:] budget in bytes. Zero or negative
	// omits the option and leaves the limit to the instance.
	MaxSize int64
	// UserAgent is sent with every request. Empty selects DefaultUserAgent.
	UserAgent string
	// MaxRetries is how many times a retryable response (429 or 5xx) is
	// retried. Zero or negative selects DefaultMaxRetries.
	MaxRetries int
	// RetryDelay is the initial wait between retries when the server sends no
	// Retry-After header. It doubles on each further retry. Zero or negative
	// selects DefaultRetryDelay.
	RetryDelay time.Duration
	// Locale is the OSM locale key used to fetch name-translation relations,
	// for example "ru", "be", "zh-Hans" or "sr-Latn". Empty disables the
	// translation stream, matching the generator: it only consults the
	// localization cache when its preferred localization is non-empty.
	Locale string
	// ZoneSampleGrid is the number of is_in sample points per bbox axis used
	// to discover the admin and place zones that contain the bbox. Zero or
	// negative selects DefaultZoneSampleGrid; the value is clamped to
	// 1..MaxZoneSampleGrid. A 1x1 grid samples the bbox center only.
	ZoneSampleGrid int
	// ZoneMarginDegrees expands the bbox of the place-relation discovery query
	// by this many degrees on every side, so a place boundary that contains
	// the bbox but has no member way inside it is still found. Zero selects
	// DefaultZoneMarginDegrees; a negative value disables the expansion. The
	// value is capped at MaxZoneMarginDegrees. The expanded box is clamped to
	// the valid latitude and longitude ranges and never wraps across the
	// antimeridian.
	ZoneMarginDegrees float64
	// Logger receives per-way and per-relation warnings about malformed or
	// unusable geometry. Nil selects slog.Default().
	Logger *slog.Logger
}

// Repository implements the raw and projected osmrepo interfaces backed by an
// Overpass endpoint. It is safe for concurrent use: the generator reads address
// nodes and ways at the same time.
type Repository struct {
	url          string
	headers      map[string]string
	bbox         orb.Bound
	timeout      time.Duration
	queryTimeout time.Duration
	maxSize      int64
	userAgent    string
	maxRetries   int
	retryDelay   time.Duration
	locale       string
	zoneGrid     int
	zoneMargin   float64
	logger       *slog.Logger
	client       *http.Client

	mu        sync.Mutex
	timestamp string // first non-empty osm3s.timestamp_osm_base seen

	// Counts runs one out count query per stream. The result (including a
	// failure, which leaves the affected stream at zero) is cached so the
	// progress stages that ask cannot repeat the queries.
	countsOnce sync.Once
	counts     osmrepo.Counts
	countsErr  error

	// planCounts caches the per-tile counts of PlanTiles by bbox, including
	// failures, so a plan never counts the same tile twice.
	planMu     sync.Mutex
	planCounts map[string]tileCount

	// The relation scan and the translation scan are expensive and global, so
	// each runs once and is replayed: the generator calls IterRelations for
	// the fill-cache pass and again for the parse pass, and may call
	// IterTranslations once.
	relOnce   sync.Once
	relList   []osmrepo.Relation
	relErr    error
	transOnce sync.Once
	transList []osmrepo.NameTranslation
	transErr  error

	// Zone discovery is several queries and the generator calls IterZones
	// once, so its result is cached as well.
	zoneOnce sync.Once
	zoneList []osmrepo.Zone
	zoneErr  error

	// polys holds the geometry of the relations from that scan. It is
	// immutable once the scan completes, but reads race with the scan's
	// writes, hence the lock.
	polysMu sync.RWMutex
	polys   map[int64]orb.MultiPolygon
}

// response is the Overpass JSON envelope. Elements stay raw so each one is
// decoded according to its type.
type response struct {
	OSM3S struct {
		TimestampOSMBase string `json:"timestamp_osm_base"`
	} `json:"osm3s"`
	Elements []json.RawMessage `json:"elements"`
	Remark   string            `json:"remark"`
}

// New validates cfg, fills in defaults and builds the HTTP repository.
func New(cfg Config) (*Repository, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("overpass: URL is required")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("overpass: parse URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("overpass: URL %q must be an absolute http(s) URL", cfg.URL)
	}
	if err := validateBBox(cfg.BBox); err != nil {
		return nil, err
	}
	if cfg.Locale != "" && !localePattern.MatchString(cfg.Locale) {
		return nil, fmt.Errorf("overpass: locale %q is not a safe OSM locale key (want %s)", cfg.Locale, localePattern)
	}
	if math.IsNaN(cfg.ZoneMarginDegrees) || math.IsInf(cfg.ZoneMarginDegrees, 0) {
		return nil, fmt.Errorf("overpass: zone margin %v is not finite", cfg.ZoneMarginDegrees)
	}

	r := &Repository{
		url:          cfg.URL,
		bbox:         cfg.BBox,
		timeout:      cfg.Timeout,
		queryTimeout: cfg.QueryTimeout,
		maxSize:      cfg.MaxSize,
		userAgent:    cfg.UserAgent,
		maxRetries:   cfg.MaxRetries,
		retryDelay:   cfg.RetryDelay,
		locale:       cfg.Locale,
		zoneGrid:     cfg.ZoneSampleGrid,
		zoneMargin:   cfg.ZoneMarginDegrees,
		logger:       cfg.Logger,
		polys:        make(map[int64]orb.MultiPolygon),
	}
	if len(cfg.Headers) > 0 {
		r.headers = make(map[string]string, len(cfg.Headers))
		for key, value := range cfg.Headers {
			r.headers[key] = value
		}
	}
	if r.timeout <= 0 {
		r.timeout = DefaultTimeout
	}
	if r.queryTimeout <= 0 {
		r.queryTimeout = DefaultQueryTimeout
	}
	if r.maxSize < 0 {
		r.maxSize = 0
	}
	if r.userAgent == "" {
		r.userAgent = DefaultUserAgent
	}
	if r.maxRetries <= 0 {
		r.maxRetries = DefaultMaxRetries
	}
	if r.retryDelay <= 0 {
		r.retryDelay = DefaultRetryDelay
	}
	if r.zoneGrid <= 0 {
		r.zoneGrid = DefaultZoneSampleGrid
	}
	r.zoneGrid = min(r.zoneGrid, MaxZoneSampleGrid)
	if r.zoneMargin == 0 {
		r.zoneMargin = DefaultZoneMarginDegrees
	}
	if r.zoneMargin < 0 {
		r.zoneMargin = 0
	}
	r.zoneMargin = min(r.zoneMargin, MaxZoneMarginDegrees)
	if r.logger == nil {
		r.logger = slog.Default()
	}
	r.client = &http.Client{Timeout: r.timeout}

	return r, nil
}

func validateBBox(b orb.Bound) error {
	for _, c := range []struct {
		name  string
		value float64
	}{
		{"min lon", b.Min.X()},
		{"min lat", b.Min.Y()},
		{"max lon", b.Max.X()},
		{"max lat", b.Max.Y()},
	} {
		if math.IsNaN(c.value) || math.IsInf(c.value, 0) {
			return fmt.Errorf("overpass: bbox %s is not finite", c.name)
		}
	}
	if !(b.Min.X() < b.Max.X()) {
		return fmt.Errorf("overpass: bbox min lon %v must be less than max lon %v", b.Min.X(), b.Max.X())
	}
	if !(b.Min.Y() < b.Max.Y()) {
		return fmt.Errorf("overpass: bbox min lat %v must be less than max lat %v", b.Min.Y(), b.Max.Y())
	}
	return nil
}

// Stats reports no coordinate cache: Overpass ways carry their coordinates.
func (r *Repository) Stats() osmrepo.CoordCacheStats { return osmrepo.CoordCacheStats{} }

// NodeCoords implements osmrepo.RawRepository. Overpass ways carry their node
// coordinates, so the generator never needs a separate lookup; every id is
// reported as missing.
func (r *Repository) NodeCoords(ids []osm.NodeID, dst []osmrepo.NodeCoord) error {
	for i := range ids {
		dst[i] = osmrepo.NodeCoord{}
	}
	return nil
}

// Metadata implements osmrepo.RawRepository. The date is parsed from the first
// osm3s.timestamp_osm_base seen, when it is RFC3339. An unparseable timestamp
// still pins the run but leaves DateCreated zero.
func (r *Repository) Metadata() osmrepo.Metadata {
	r.mu.Lock()
	ts := r.timestamp
	r.mu.Unlock()

	md := osmrepo.Metadata{Source: "overpass"}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		md.DateCreated = t
	}
	return md
}

// syncTimestamp pins the repository to the first non-empty snapshot timestamp
// and rejects a later response from a different snapshot.
func (r *Repository) syncTimestamp(ts string) error {
	if ts == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timestamp == "" {
		r.timestamp = ts
		return nil
	}
	if r.timestamp != ts {
		return fmt.Errorf("overpass: data timestamp changed from %q to %q", r.timestamp, ts)
	}
	return nil
}

// Close releases idle HTTP connections.
func (r *Repository) Close() error {
	r.client.CloseIdleConnections()
	return nil
}

// query posts one Overpass QL program and returns its raw elements. Retryable
// responses (429 and 5xx) are retried maxRetries times with backoff, honoring
// Retry-After seconds; any other HTTP error fails immediately.
func (r *Repository) query(ctx context.Context, ql string) ([]json.RawMessage, error) {
	body := url.Values{"data": {ql}}.Encode()

	var lastErr error
	delay := r.retryDelay
	for attempt := 0; attempt <= r.maxRetries; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, delay); err != nil {
				return nil, err
			}
		}

		elements, retry, retryAfter, err := r.queryOnce(ctx, body)
		if err == nil {
			return elements, nil
		}
		lastErr = err
		if !retry {
			return nil, err
		}
		switch {
		case retryAfter != nil:
			delay = *retryAfter
		case delay > 0:
			delay = min(delay*2, maxRetryDelay)
		default:
			delay = r.retryDelay
		}
	}
	return nil, fmt.Errorf("overpass: query failed after %d attempts: %w", r.maxRetries+1, lastErr)
}

// queryOnce performs one HTTP attempt. retry reports whether the response is
// transient (429 or 5xx); retryAfter is set when the server sent a usable
// Retry-After value.
func (r *Repository) queryOnce(ctx context.Context, body string) (elements []json.RawMessage, retry bool, retryAfter *time.Duration, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, r.url, strings.NewReader(body))
	if err != nil {
		return nil, false, nil, fmt.Errorf("overpass: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", r.userAgent)
	for key, value := range r.headers {
		req.Header.Set(key, value)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, false, nil, fmt.Errorf("overpass: request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, nil, fmt.Errorf("overpass: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if retry {
			if d, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
				retryAfter = &d
			}
		}
		return nil, retry, retryAfter, fmt.Errorf("overpass: HTTP %s: %s", resp.Status, truncateBody(respBody))
	}

	var env response
	if err := json.Unmarshal(respBody, &env); err != nil {
		return nil, false, nil, fmt.Errorf("overpass: decode response: %w (body %s)", err, truncateBody(respBody))
	}
	if env.Remark != "" {
		return nil, false, nil, fmt.Errorf("overpass: query remark: %s (body %s)", env.Remark, truncateBody(respBody))
	}
	if err := r.syncTimestamp(env.OSM3S.TimestampOSMBase); err != nil {
		return nil, false, nil, err
	}
	return env.Elements, false, nil, nil
}

// parseRetryAfter reads a Retry-After value expressed in seconds. The second
// result is false for HTTP-date, malformed and negative values, which fall back
// to the configured backoff.
func parseRetryAfter(value string) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	secs, err := strconv.Atoi(value)
	if err != nil || secs < 0 {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncateBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > maxErrorBody {
		return s[:maxErrorBody] + "..."
	}
	return s
}
