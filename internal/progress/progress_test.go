package progress

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func testLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func fixedClock(t *testing.T, start time.Time) (func() time.Time, func(time.Duration)) {
	t.Helper()
	var mu sync.Mutex
	now := start
	return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}, func(d time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(d)
		}
}

func TestPlainStartProgressDone(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, advance := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:          Plain,
		Logger:        testLogger(&buf),
		Now:           clock,
		PlainInterval: time.Hour,
	})
	defer tr.Close()

	parse := tr.Group("parse")
	nodes := parse.Counter("nodes", 100, Count)
	nodes.Add(50)
	advance(10 * time.Second)
	tr.plainTick(clock())

	out := buf.String()
	if !strings.Contains(out, "parse/nodes: started") {
		t.Fatalf("missing start line:\n%s", out)
	}
	if !strings.Contains(out, "parse/nodes: 50.0% (50/100), 5/s") {
		t.Fatalf("missing progress line:\n%s", out)
	}

	advance(10 * time.Second)
	nodes.Add(50)
	nodes.Done()
	parse.Done()

	out = buf.String()
	if !strings.Contains(out, "parse/nodes: done in 20s") {
		t.Fatalf("missing done line:\n%s", out)
	}
}

func TestPlainUpdateThresholds(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, advance := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:          Plain,
		Logger:        testLogger(&buf),
		Now:           clock,
		PlainInterval: time.Hour,
	})
	defer tr.Close()

	c := tr.Counter("points", 1000, Count)
	c.Add(10) // 1%
	advance(10 * time.Second)
	tr.plainTick(clock())
	if got := strings.Count(buf.String(), "progress] points:"); got != 1 {
		t.Fatalf("expected only the start line, got %d lines:\n%s", got, buf.String())
	}

	c.Add(200) // 21%
	advance(6 * time.Second)
	tr.plainTick(clock())
	if !strings.Contains(buf.String(), "21.0%") {
		t.Fatalf("missing 21%% update:\n%s", buf.String())
	}
}

func TestPlainIntervalFallback(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, advance := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:          Plain,
		Logger:        testLogger(&buf),
		Now:           clock,
		PlainInterval: 30 * time.Second,
	})
	defer tr.Close()

	c := tr.Counter("points", 0, Count)
	c.Add(1234)
	advance(31 * time.Second)
	tr.plainTick(clock())
	if !strings.Contains(buf.String(), "points: 1.2K processed") {
		t.Fatalf("missing interval update:\n%s", buf.String())
	}
}

func TestTTYFrameNestingAndWidth(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, advance := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:    TTY,
		Writer:  &buf,
		Logger:  testLogger(&buf),
		Now:     clock,
		Width:   100,
		Refresh: time.Hour,
	})
	defer tr.Close()

	parse := tr.Group("parse")
	nodesWays := parse.Group("nodes and ways")
	nodes := nodesWays.Counter("nodes", 1000, Count)
	nodes.Add(420)
	advance(10 * time.Second)

	tr.mu.Lock()
	lines := tr.frameLocked(100, 0, false)
	tr.mu.Unlock()

	if len(lines) < 4 {
		t.Fatalf("expected nested frame, got %d lines: %#v", len(lines), lines)
	}
	for _, want := range []string{"generate", "  parse", "    nodes and ways", "      nodes"} {
		found := false
		for _, line := range lines {
			if strings.Contains(line, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("frame missing %q:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	for _, line := range lines {
		if len(line) > 100 {
			t.Fatalf("line wider than terminal: %q", line)
		}
	}
	if !strings.Contains(strings.Join(lines, "\n"), "[") {
		t.Fatalf("frame has no bar:\n%s", strings.Join(lines, "\n"))
	}
}

func TestTTYNarrowKeepsBar(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, _ := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:    TTY,
		Writer:  &buf,
		Logger:  testLogger(&buf),
		Now:     clock,
		Width:   50,
		Refresh: time.Hour,
	})
	defer tr.Close()

	c := tr.Counter("a very long stage name that needs truncation", 1_000_000, Count)
	c.Add(500_000)

	tr.mu.Lock()
	lines := tr.frameLocked(50, 0, false)
	tr.mu.Unlock()

	for _, line := range lines {
		if len(line) > 50 {
			t.Fatalf("line wider than terminal: %q", line)
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[") || !strings.Contains(joined, "]") {
		t.Fatalf("narrow frame dropped the bar:\n%s", joined)
	}
	if !strings.Contains(joined, "%") {
		t.Fatalf("narrow frame dropped the percentage:\n%s", joined)
	}
}

func TestTTYLargeCountsFit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, advance := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:    TTY,
		Writer:  &buf,
		Logger:  testLogger(&buf),
		Now:     clock,
		Width:   80,
		Refresh: time.Hour,
	})
	defer tr.Close()

	c := tr.Counter("nodes", 605_894_369, Count)
	c.Add(110_000_000)
	advance(2 * time.Minute)

	tr.mu.Lock()
	lines := tr.frameLocked(80, 0, false)
	tr.mu.Unlock()

	joined := strings.Join(lines, "\n")
	for _, line := range lines {
		if len(line) > 80 {
			t.Fatalf("line wider than terminal: %q", line)
		}
	}
	if !strings.Contains(joined, "110M / 605.9M") {
		t.Fatalf("large counters were dropped:\n%s", joined)
	}
	if !strings.Contains(joined, "%") || !strings.Contains(joined, "[") {
		t.Fatalf("bar or percentage was dropped:\n%s", joined)
	}
}

func TestTTYFrameHeightLimit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, _ := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:    TTY,
		Writer:  &buf,
		Logger:  testLogger(&buf),
		Now:     clock,
		Width:   100,
		Refresh: time.Hour,
	})
	defer tr.Close()

	for i := 0; i < 10; i++ {
		c := tr.Counter("stage", 10, Count)
		c.Add(5)
	}

	tr.mu.Lock()
	lines := tr.frameLocked(100, 6, false)
	tr.mu.Unlock()

	if len(lines) > 5 {
		t.Fatalf("frame has %d lines for height 6: %#v", len(lines), lines)
	}
	if !strings.HasPrefix(lines[0], "generate") {
		t.Fatalf("root line was dropped: %#v", lines)
	}
}

func TestLogWriterClearsFrame(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, _ := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:    TTY,
		Writer:  &buf,
		Logger:  testLogger(&buf),
		Now:     clock,
		Width:   80,
		Refresh: time.Hour,
	})
	defer tr.Close()

	c := tr.Counter("points", 100, Count)
	c.Add(50)
	tr.mu.Lock()
	tr.drawLocked(false)
	lines := tr.prevLines
	tr.mu.Unlock()
	if lines == 0 {
		t.Fatal("frame was not drawn")
	}

	if _, err := tr.LogWriter().Write([]byte("log line\n")); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	remaining := tr.prevLines
	tr.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("log write did not clear the frame (%d lines left)", remaining)
	}
	if !strings.Contains(buf.String(), "log line\n") {
		t.Fatalf("log line missing:\n%q", buf.String())
	}
}

func TestNilStage(t *testing.T) {
	var tr *Tracker
	if got := tr.Group("x"); got != nil {
		t.Fatal("nil tracker group returned a stage")
	}
	var s *Stage
	s.Add(1)
	s.Set(1)
	s.SetTotal(1)
	s.Done()
	s.Fail(nil)
	if got := s.Group("x"); got != nil {
		t.Fatal("nil stage group returned a stage")
	}
	if got := s.Path(); got != "" {
		t.Fatalf("nil stage path = %q", got)
	}
	tr.Close()
}

func TestFormatUnits(t *testing.T) {
	cases := []struct {
		v    int64
		unit Unit
		want string
	}{
		{999, Count, "999"},
		{1500, Count, "1.5K"},
		{1_604_668, Count, "1.6M"},
		{605_894_369, Count, "605.9M"},
		{999, Bytes, "999 B"},
		{1000, Bytes, "1 KB"},
		{1500, Bytes, "1.5 KB"},
		{4_218_751_922, Bytes, "4.2 GB"},
	}
	for _, c := range cases {
		if got := formatUnit(c.v, c.unit); got != c.want {
			t.Errorf("formatUnit(%d, %d) = %q, want %q", c.v, c.unit, got, c.want)
		}
	}
}

func TestTrackerViewFrameDrawsANSITwice(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, _ := fixedClock(t, now)
	var buf bytes.Buffer
	tr := New("generate", Options{
		Mode:    TTY,
		Writer:  &buf,
		Logger:  testLogger(&buf),
		Now:     clock,
		Width:   80,
		Refresh: time.Hour,
	})
	defer tr.Close()

	c := tr.Counter("points", 100, Count)
	c.Add(50)

	tr.mu.Lock()
	tr.drawLocked(false)
	tr.mu.Unlock()
	first := buf.Len()
	if first == 0 {
		t.Fatal("first frame was not written")
	}

	tr.mu.Lock()
	tr.drawLocked(false)
	tr.mu.Unlock()
	second := buf.String()[first:]
	if !strings.Contains(second, "\x1b[2A") {
		t.Fatalf("second frame did not rewind:\n%q", second)
	}
}
