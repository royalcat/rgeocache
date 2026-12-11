// Package postpass implements both osmrepo.RawRepository and the projected
// osmrepo.Repository on top of a Postpass (https://postpass.geofabrik.de) SQL
// endpoint.
//
// IterAddressNodes reads postpass_point. IterWays merges postpass_line and
// postpass_polygon, so every way carries the generator's exact OSM node ids and
// coordinates. IterRelations reads the building and area relations the
// generator consumes from postpass_polygon and records each polygon for
// RelationPolygon, so relation geometry never has to be assembled from member
// ways. IterTranslations reads name-translation relations from
// planet_osm_rels when Config.Locale is set. IterZones reads admin and place
// zone relations with their unclipped polygons. Because ways carry their
// coordinates, NodeCoords reports every node as missing; the generator never
// needs it.
//
// Every stream is classified with the shared osmrepo rules before it is
// yielded, so the generator sees the same way and relation kinds as it does
// from a PBF file. The projected domain streams (IterAddressPoints,
// IterWayFeatures, IterRelationFeatures) apply the shared osmrepo projection
// helpers to the same raw streams, so generation does not need the adapter.
//
// The queries return a projected tags object instead of the full tags column:
// only the keys the classification and the projections read are selected (see
// tags.go), so responses stay small. The only tags restored client-side are the
// relation type, which Postpass reads into a flex variable and therefore does
// not store, and no others; a consumer of the raw interface sees the projected
// tag set, not the full OSM tags.
//
// Postpass runs osm2pgsql flex, which reads the relation type into a variable,
// so the tags stored in postpass_polygon do not contain a type tag. The table
// only holds relations flex processed as polygons (boundary and multipolygon),
// and the source restores the tag as type=multipolygon on every geometry
// relation whose tags omit it; the shared classifier treats multipolygon and
// boundary alike. Localization relations come from planet_osm_rels, whose tags
// still carry type.
//
// Every response carries a replication timestamp in postpass_properties. A
// single Repository remembers the first non-empty timestamp and rejects later
// responses from a different replication state, so one run cannot mix data
// from two snapshots. Empty timestamps are ignored.
//
// The endpoint rejects a trailing semicolon in the submitted SQL, so the query
// builders below omit it.
package postpass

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

// Defaults applied by New when a Config field is zero.
const (
	DefaultURL        = "https://postpass.geofabrik.de/api/interpreter"
	DefaultPageSize   = 1000
	MaxPageSize       = 5000
	DefaultTimeout    = 2 * time.Minute
	DefaultUserAgent  = "rgeocache/1.0 (+https://github.com/royalcat/rgeocache)"
	DefaultMaxRetries = 3
	DefaultRetryDelay = time.Second
)

// maxErrorBody is how much of an HTTP error body is kept in an error message.
const maxErrorBody = 512

// Config configures a Postpass repository.
type Config struct {
	// URL is the Postpass interpreter endpoint. Empty selects DefaultURL.
	URL string
	// BBox is the required geographic envelope to read. Ways and relations
	// must intersect it (a bounding-box overlap alone is not enough), and
	// fillable area relations are clipped to it so the area fill cannot scatter
	// points beyond the envelope. The generator still applies its own filters.
	BBox orb.Bound
	// PageSize is the number of rows fetched per query. Zero selects
	// DefaultPageSize; the value is clamped to 1..MaxPageSize.
	PageSize int
	// Timeout bounds one HTTP request. Zero selects DefaultTimeout.
	Timeout time.Duration
	// UserAgent is sent with every request. Empty selects DefaultUserAgent.
	UserAgent string
	// MaxRetries is how many times a retryable response is retried. Zero
	// selects DefaultMaxRetries.
	MaxRetries int
	// RetryDelay is the wait between attempts when the server sends no
	// Retry-After header. Zero selects DefaultRetryDelay.
	RetryDelay time.Duration
	// Locale is the OSM locale key used to fetch name-translation relations,
	// for example "ru", "be", "zh-Hans" or "sr-Latn". Empty disables the
	// localization stream, matching the generator: it only consults the
	// localization cache when its preferred localization is non-empty.
	Locale string
	// Logger receives per-object warnings about malformed or unusable ways
	// and relations. Nil selects slog.Default().
	Logger *slog.Logger
}

// Repository is an osmrepo.RawRepository backed by a Postpass SQL endpoint.
type Repository struct {
	url        string
	bbox       orb.Bound
	pageSize   int
	timeout    time.Duration
	userAgent  string
	maxRetries int
	retryDelay time.Duration
	locale     string
	logger     *slog.Logger
	client     *http.Client

	mu        sync.Mutex
	timestamp string // first non-empty replication timestamp seen

	// Counts runs one aggregate query over the bbox; the repository caches
	// the result (including a failure, which reports zero) so the two progress
	// stages that ask do not repeat it.
	countsOnce sync.Once
	counts     osmrepo.Counts
	countsErr  error

	// planCounts caches the per-tile counts of PlanTiles by bbox, including
	// failures, so a plan never counts the same tile twice.
	planMu     sync.Mutex
	planCounts map[string]tileCount

	// polys holds the geometry of the relations yielded by the current
	// IterRelations call. Workers resolve it through RelationPolygon, possibly
	// while the iterator's coroutine is still fetching pages.
	polysMu sync.RWMutex
	polys   map[int64]orb.MultiPolygon
}

// response is the Postpass answer envelope returned with options[geojson]=false.
type response struct {
	PostpassProperties postpassProperties `json:"postpass_properties"`
	Result             []json.RawMessage  `json:"result"`
}

type postpassProperties struct {
	Timestamp string `json:"timestamp"`
}

// New validates cfg, fills in defaults and builds the HTTP repository.
func New(cfg Config) (*Repository, error) {
	if err := validateBBox(cfg.BBox); err != nil {
		return nil, err
	}
	if cfg.Locale != "" && !localePattern.MatchString(cfg.Locale) {
		return nil, fmt.Errorf("postpass: locale %q is not a safe OSM locale key (want %s)", cfg.Locale, localePattern)
	}

	r := &Repository{
		url:        cfg.URL,
		bbox:       cfg.BBox,
		pageSize:   cfg.PageSize,
		timeout:    cfg.Timeout,
		userAgent:  cfg.UserAgent,
		maxRetries: cfg.MaxRetries,
		retryDelay: cfg.RetryDelay,
		locale:     cfg.Locale,
		logger:     cfg.Logger,
	}
	if r.url == "" {
		r.url = DefaultURL
	}
	u, err := url.Parse(r.url)
	if err != nil {
		return nil, fmt.Errorf("postpass: parse URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("postpass: URL %q must be an absolute http(s) URL", r.url)
	}
	if r.pageSize <= 0 {
		r.pageSize = DefaultPageSize
	}
	if r.pageSize > MaxPageSize {
		r.pageSize = MaxPageSize
	}
	if r.timeout <= 0 {
		r.timeout = DefaultTimeout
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
			return fmt.Errorf("postpass: bbox %s is not finite", c.name)
		}
	}
	if !(b.Min.X() < b.Max.X()) {
		return fmt.Errorf("postpass: bbox min lon %v must be less than max lon %v", b.Min.X(), b.Max.X())
	}
	if !(b.Min.Y() < b.Max.Y()) {
		return fmt.Errorf("postpass: bbox min lat %v must be less than max lat %v", b.Min.Y(), b.Max.Y())
	}
	return nil
}

// NodeCoords implements osmrepo.RawRepository. Postpass ways carry their node
// coordinates, so the generator never needs a separate lookup; every id is
// reported as missing.
func (r *Repository) NodeCoords(ids []osm.NodeID, dst []osmrepo.NodeCoord) error {
	for i := range ids {
		dst[i] = osmrepo.NodeCoord{}
	}
	return nil
}

// Stats reports no coordinate cache: Postpass serves coordinates with its ways.
func (r *Repository) Stats() osmrepo.CoordCacheStats { return osmrepo.CoordCacheStats{} }

// Close releases idle HTTP connections.
func (r *Repository) Close() error {
	r.client.CloseIdleConnections()
	return nil
}

// Metadata implements osmrepo.RawRepository. The timestamp is the first
// replication timestamp seen, parsed as RFC3339 when possible.
func (r *Repository) Metadata() osmrepo.Metadata {
	r.mu.Lock()
	ts := r.timestamp
	r.mu.Unlock()

	md := osmrepo.Metadata{Source: "postpass"}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		md.DateCreated = t
	}
	return md
}

// syncTimestamp pins the repository to the first non-empty replication
// timestamp and rejects a later response from a different snapshot.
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
		return fmt.Errorf("postpass: replication timestamp changed from %q to %q", r.timestamp, ts)
	}
	return nil
}

// query posts sql to the endpoint and returns the raw result rows.
func (r *Repository) query(ctx context.Context, sql string) ([]json.RawMessage, error) {
	form := url.Values{
		"data":             {sql},
		"options[geojson]": {"false"},
	}
	body := form.Encode()

	var lastErr error
	var delay time.Duration
	for attempt := 0; attempt <= r.maxRetries; attempt++ {
		if delay > 0 {
			if err := sleepContext(ctx, delay); err != nil {
				return nil, err
			}
		}

		rows, retry, wait, err := r.queryOnce(ctx, body)
		if err == nil {
			return rows, nil
		}
		lastErr = err
		if !retry {
			return nil, err
		}
		delay = wait
	}
	return nil, fmt.Errorf("postpass: query failed after %d attempts: %w", r.maxRetries+1, lastErr)
}

// queryOnce performs one HTTP attempt. retry reports whether the response is
// transient (429 or 5xx); wait is the delay requested by Retry-After.
func (r *Repository) queryOnce(ctx context.Context, body string) (rows []json.RawMessage, retry bool, wait time.Duration, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, r.url, strings.NewReader(body))
	if err != nil {
		return nil, false, 0, fmt.Errorf("postpass: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", r.userAgent)

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, false, 0, fmt.Errorf("postpass: request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, 0, fmt.Errorf("postpass: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if retry {
			wait = r.retryDelay
			if d, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
				wait = d
			}
		}
		return nil, retry, wait, fmt.Errorf("postpass: HTTP %s: %s", resp.Status, truncateBody(respBody))
	}

	var env response
	if err := json.Unmarshal(respBody, &env); err != nil {
		return nil, false, 0, fmt.Errorf("postpass: decode response: %w (body %s)", err, truncateBody(respBody))
	}
	if err := r.syncTimestamp(env.PostpassProperties.Timestamp); err != nil {
		return nil, false, 0, err
	}
	return env.Result, false, 0, nil
}

// parseRetryAfter reads a Retry-After value expressed in seconds. The second
// result is false for HTTP-date, malformed and negative values, which fall
// back to the configured retry delay.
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
