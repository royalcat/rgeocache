// Package progress renders hierarchical progress for long-running commands.
//
// A Tracker owns a tree of stages: groups are headers and counters are leaf
// bars. On a terminal the tree is redrawn in place; when the output is not a
// terminal (CI logs, redirected stderr) the tracker emits sparse, plain log
// lines instead.
package progress

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

// Mode selects how progress is rendered.
type Mode int

const (
	// Auto renders in place on a terminal and as plain log lines otherwise.
	Auto Mode = iota
	// Plain always emits plain log lines.
	Plain
	// TTY always renders the in-place frame, even when the writer is not a
	// terminal. It is intended for tests and demos.
	TTY
)

// Unit selects how counters are formatted.
type Unit int

const (
	// Count formats values with K/M/B suffixes.
	Count Unit = iota
	// Bytes formats values with KB/MB/GB suffixes.
	Bytes
)

const (
	defaultRefresh       = 200 * time.Millisecond
	defaultPlainInterval = 60 * time.Second
	plainMinGap          = 5 * time.Second
)

// Options configures a Tracker.
type Options struct {
	// Writer receives the in-place frame. Defaults to os.Stderr.
	Writer io.Writer
	// Logger receives plain-mode progress lines. Defaults to slog.Default().
	Logger *slog.Logger
	// Mode selects the renderer. Auto detects a terminal on Writer.
	Mode Mode
	// Width overrides the detected terminal width when non-zero.
	Width int
	// Height overrides the detected terminal height when non-zero.
	Height int
	// Refresh is the in-place frame refresh interval.
	Refresh time.Duration
	// PlainInterval is the longest time between plain-mode progress lines.
	PlainInterval time.Duration
	// Now is the clock used for rates and elapsed time. Defaults to time.Now.
	Now func() time.Time
}

// Tracker is the root of a progress tree.
type Tracker struct {
	mu     sync.Mutex
	title  string
	mode   Mode
	writer io.Writer
	logger *slog.Logger
	now    func() time.Time

	width         int
	height        int
	refresh       time.Duration
	plainInterval time.Duration

	root    *Stage
	started time.Time
	closed  bool

	prevLines int

	stop chan struct{}
	done chan struct{}
}

// Stage is one node of the progress tree. A stage is either a group (a header
// with children) or a counter (a leaf bar). Methods are safe to call on a nil
// *Stage, so callers can use an optional tracker without branches.
type Stage struct {
	t    *Tracker
	name string
	unit Unit
	kind stageKind

	total   atomic.Int64
	current atomic.Int64
	done    atomic.Bool

	started  time.Time
	finished time.Time
	failed   error

	parent   *Stage
	children []*Stage
	depth    int

	lastLog    time.Time
	lastBucket int
}

type stageKind uint8

const (
	kindGroup stageKind = iota
	kindCounter
)

// New creates a tracker with the given title.
func New(title string, opts Options) *Tracker {
	if opts.Writer == nil {
		opts.Writer = os.Stderr
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Refresh <= 0 {
		opts.Refresh = defaultRefresh
	}
	if opts.PlainInterval <= 0 {
		opts.PlainInterval = defaultPlainInterval
	}

	mode := opts.Mode
	if mode == Auto {
		if isTerminal(opts.Writer) && os.Getenv("TERM") != "dumb" {
			mode = TTY
		} else {
			mode = Plain
		}
	}

	t := &Tracker{
		title:         title,
		mode:          mode,
		writer:        opts.Writer,
		logger:        opts.Logger,
		now:           opts.Now,
		width:         opts.Width,
		height:        opts.Height,
		refresh:       opts.Refresh,
		plainInterval: opts.PlainInterval,
		started:       opts.Now(),
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
	}
	t.root = &Stage{
		t:        t,
		name:     title,
		kind:     kindGroup,
		depth:    0,
		started:  t.started,
		lastLog:  t.started,
		finished: time.Time{},
	}
	go t.loop()
	return t
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// Group adds a top-level group stage.
func (t *Tracker) Group(name string) *Stage {
	if t == nil {
		return nil
	}
	return t.root.add(name, kindGroup, 0, Count)
}

// Counter adds a top-level counter stage.
func (t *Tracker) Counter(name string, total int64, unit Unit) *Stage {
	if t == nil {
		return nil
	}
	return t.root.add(name, kindCounter, total, unit)
}

// Group adds a nested group stage.
func (s *Stage) Group(name string) *Stage {
	if s == nil {
		return nil
	}
	return s.add(name, kindGroup, 0, Count)
}

// Counter adds a nested counter stage.
func (s *Stage) Counter(name string, total int64, unit Unit) *Stage {
	if s == nil {
		return nil
	}
	return s.add(name, kindCounter, total, unit)
}

func (s *Stage) add(name string, kind stageKind, total int64, unit Unit) *Stage {
	t := s.t
	t.mu.Lock()
	now := t.now()
	child := &Stage{
		t:          t,
		name:       name,
		unit:       unit,
		kind:       kind,
		parent:     s,
		depth:      s.depth + 1,
		started:    now,
		lastLog:    now,
		lastBucket: 0,
	}
	child.total.Store(total)
	s.children = append(s.children, child)
	t.mu.Unlock()

	if t.mode == Plain {
		t.logStart(child)
	}
	return child
}

// Add increments the counter by n.
func (s *Stage) Add(n int64) {
	if s == nil || s.kind != kindCounter || s.done.Load() {
		return
	}
	s.current.Add(n)
}

// Set sets the counter to n.
func (s *Stage) Set(n int64) {
	if s == nil || s.kind != kindCounter || s.done.Load() {
		return
	}
	s.current.Store(n)
}

// SetTotal sets the counter total.
func (s *Stage) SetTotal(n int64) {
	if s == nil || s.kind != kindCounter {
		return
	}
	s.total.Store(n)
}

// Done marks the stage as finished.
func (s *Stage) Done() {
	if s == nil {
		return
	}
	s.finish(nil)
}

// Fail marks the stage as finished with an error.
func (s *Stage) Fail(err error) {
	if s == nil {
		return
	}
	s.finish(err)
}

func (s *Stage) finish(err error) {
	s.t.mu.Lock()
	if s.done.Load() {
		s.t.mu.Unlock()
		return
	}
	s.done.Store(true)
	s.finished = s.t.now()
	s.failed = err
	s.t.mu.Unlock()
	if s.t.mode == Plain {
		s.t.logDone(s)
	}
}

// Path returns the slash-separated stage path without the tracker title.
func (s *Stage) Path() string {
	if s == nil {
		return ""
	}
	var names []string
	for n := s; n != nil && n.parent != nil; n = n.parent {
		names = append(names, n.name)
	}
	for i, j := 0, len(names)-1; i < j; i, j = i+1, j-1 {
		names[i], names[j] = names[j], names[i]
	}
	return strings.Join(names, "/")
}

// TTY reports whether the tracker renders the in-place frame.
func (t *Tracker) TTY() bool {
	return t != nil && t.mode == TTY
}

// LogWriter returns a writer for the standard log package (or another console
// writer) that clears the live frame before writing a record, so log lines do
// not corrupt the dashboard.
func (t *Tracker) LogWriter() io.Writer {
	if t == nil || !t.TTY() {
		return os.Stderr
	}
	return &logWriter{t: t}
}

type logWriter struct {
	t *Tracker
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.t.mu.Lock()
	defer w.t.mu.Unlock()
	if !w.t.closed {
		w.t.clearFrameLocked()
	}
	return w.t.writer.Write(p)
}

// Close stops the renderer and leaves the final frame (TTY) on screen.
// It is safe to call more than once.
func (t *Tracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	close(t.stop)
	t.mu.Unlock()

	<-t.done

	if t.mode == TTY {
		t.mu.Lock()
		if t.hasStagesLocked() {
			t.drawLocked(true)
		}
		t.mu.Unlock()
	}
}

func (t *Tracker) loop() {
	defer close(t.done)
	interval := t.refresh
	if t.mode == Plain {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if t.mode == TTY {
				t.mu.Lock()
				if !t.closed && t.hasStagesLocked() {
					t.drawLocked(false)
				}
				t.mu.Unlock()
			} else {
				t.plainTick(t.now())
			}
		case <-t.stop:
			return
		}
	}
}

func (t *Tracker) hasStagesLocked() bool {
	return len(t.root.children) > 0
}

func (t *Tracker) logStart(s *Stage) {
	if s.parent == nil {
		return
	}
	t.logger.Info(fmt.Sprintf("[progress] %s: started", s.Path()))
}

func (t *Tracker) logDone(s *Stage) {
	if s.parent == nil {
		return
	}
	elapsed := s.finished.Sub(s.started)
	if s.failed != nil {
		t.logger.Info(fmt.Sprintf("[progress] %s: failed after %s: %v", s.Path(), formatDuration(elapsed), s.failed))
		return
	}
	t.logger.Info(fmt.Sprintf("[progress] %s: done in %s", s.Path(), formatDuration(elapsed)))
}

func (t *Tracker) plainTick(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var walk func(*Stage)
	walk = func(s *Stage) {
		for _, c := range s.children {
			if c.kind == kindCounter && !c.done.Load() {
				t.plainUpdateLocked(c, now)
			}
			walk(c)
		}
	}
	walk(t.root)
}

func (t *Tracker) plainUpdateLocked(s *Stage, now time.Time) {
	elapsed := now.Sub(s.started)
	since := now.Sub(s.lastLog)
	cur := s.current.Load()
	total := s.total.Load()
	bucket := 0
	if total > 0 {
		bucket = int(100 * cur / total / 10)
		if bucket > 10 {
			bucket = 10
		}
	}
	threshold := total == 0 || bucket > s.lastBucket
	if !(threshold && since >= plainMinGap) && since < t.plainInterval {
		return
	}
	if elapsed < plainMinGap {
		return
	}

	var parts []string
	if total > 0 {
		parts = append(parts, fmt.Sprintf("%.1f%% (%s/%s)", 100*float64(cur)/float64(total), formatUnit(cur, s.unit), formatUnit(total, s.unit)))
	} else {
		parts = append(parts, fmt.Sprintf("%s processed", formatUnit(cur, s.unit)))
	}
	if rate := ratePerSecond(cur, elapsed); rate > 0 {
		parts = append(parts, formatUnit(rate, s.unit)+"/s")
	}
	if total > 0 {
		if eta, ok := etaSeconds(cur, total, elapsed); ok {
			parts = append(parts, "ETA "+formatDuration(eta))
		}
	}
	t.logger.Info(fmt.Sprintf("[progress] %s: %s", s.Path(), strings.Join(parts, ", ")))
	s.lastLog = now
	s.lastBucket = bucket
}

func formatUnit(v int64, unit Unit) string {
	if v < 0 {
		return "-" + formatUnit(-v, unit)
	}
	base := []string{"", "K", "M", "B", "T"}
	if unit == Bytes {
		base = []string{"B", "KB", "MB", "GB", "TB"}
	}
	f := float64(v)
	i := 0
	for f >= 1000 && i < len(base)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		if unit == Bytes {
			return fmt.Sprintf("%d B", v)
		}
		return fmt.Sprintf("%d", v)
	}
	s := fmt.Sprintf("%.1f", f)
	s = strings.TrimSuffix(s, ".0")
	if unit == Bytes {
		return s + " " + base[i]
	}
	return s + base[i]
}

func ratePerSecond(cur int64, elapsed time.Duration) int64 {
	if cur <= 0 || elapsed <= 0 {
		return 0
	}
	return int64(float64(cur) / elapsed.Seconds())
}

func etaSeconds(cur, total int64, elapsed time.Duration) (time.Duration, bool) {
	if cur <= 0 || total <= cur || elapsed <= 0 {
		return 0, false
	}
	rate := float64(cur) / elapsed.Seconds()
	if rate <= 0 {
		return 0, false
	}
	return time.Duration(float64(total-cur) / rate * float64(time.Second)), true
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return d.Round(10 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}
