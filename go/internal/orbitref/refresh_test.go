package orbitref

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Keep the fixture's state vector and move its GLONASS epoch and the
// independently checked RINEX generation timestamp into the test day.
func rolloverFile(t *testing.T) func(time.Time, time.Time) string {
	t.Helper()
	text := fixture(t)
	header := text[:strings.Index(text, "G05 2024")]
	record := text[strings.Index(text, "R09 2024"):]
	return func(epoch, generated time.Time) string {
		return strings.Replace(header, "20240111 091901 UTC", generated.UTC().Format("20060102 150405 UTC"), 1) +
			strings.Replace(record, "2024 01 10 12 15 00", epoch.UTC().Format("2006 01 02 15 04 05"), 1)
	}
}

func writeNavigation(w http.ResponseWriter, body string) {
	z := gzip.NewWriter(w)
	_, _ = z.Write([]byte(body))
	_ = z.Close()
}

func TestReferencePublicationAcrossNewYear(t *testing.T) {
	product := rolloverFile(t)
	midnight := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	at := midnight.Add(4 * time.Minute)
	streamTime := midnight.Add(8 * time.Minute)
	var published atomic.Bool
	var previousCalls, mergedCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2024/366/BRDC00WRD_R_20243660000_01D_MN.rnx.gz":
			previousCalls.Add(1)
			writeNavigation(w, product(midnight.Add(-2*time.Hour), midnight.Add(-time.Hour)))
		case "/2024/366/BRDC00WRD_S_20243660000_01D_MN.rnx.gz":
			previousCalls.Add(1)
			writeNavigation(w, product(midnight.Add(-15*time.Minute), midnight.Add(-7*time.Minute)))
		case "/2025/001/BRDC00WRD_S_20250010000_01D_MN.rnx.gz":
			if !published.Load() {
				http.NotFound(w, r)
				return
			}
			writeNavigation(w, product(midnight.Add(15*time.Minute), streamTime))
		case "/2025/001/BRDC00WRD_R_20250010000_01D_MN.rnx.gz":
			mergedCalls.Add(1)
			if !published.Load() {
				http.NotFound(w, r)
				return
			}
			writeNavigation(w, product(midnight.Add(90*time.Minute), midnight.Add(90*time.Minute)))
		default:
			t.Errorf("unexpected product %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	var state refreshState
	c := New(filepath.Join(t.TempDir(), "cache.json"), 18)
	c.root = server.URL
	for _, now := range []time.Time{at.In(time.FixedZone("west", -8*3600)), at.Add(time.Minute)} {
		if delay := c.refresh(context.Background(), log, &state, now); delay != publicationRetry {
			t.Fatalf("retry in %v", delay)
		}
		s := c.Snapshot(now)
		if s.Status != "delayed" || s.FetchedAt != nil || len(s.Satellites) != 1 || s.Satellites[0].Position == nil || s.Satellites[0].Extrapolated {
			t.Fatalf("expected yesterday's later in-fit orbit, no current product: %+v", s)
		}
		if _, ok := c.CurrentPosition("R09", now, now); ok {
			t.Fatal("bootstrap enabled integrity checks")
		}
	}
	if strings.Contains(buf.String(), "WARN") || strings.Count(buf.String(), "waiting for") != 1 {
		t.Fatal(buf.String())
	}
	published.Store(true)
	now := midnight.Add(12 * time.Minute)
	if delay := c.refresh(context.Background(), log, &state, now); delay != refreshInterval {
		t.Fatal(delay)
	}
	if previousCalls.Load() != 2 || mergedCalls.Load() != 2 {
		t.Fatalf("unexpected requests, previous %d merged %d", previousCalls.Load(), mergedCalls.Load())
	}
	restored := New(c.cachePath, 18)
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	for _, cat := range []*Catalogue{c, restored} {
		s := cat.Snapshot(now)
		if s.Status != "current" || s.Product != streamProduct || s.Source != streamSource || s.SourceDay != "2025-01-01" || s.GeneratedAt == nil || !s.GeneratedAt.Equal(streamTime) || s.FetchedAt == nil || !s.FetchedAt.Equal(now) {
			t.Fatal(s)
		}
		if p, ok := cat.CurrentPosition("R09", now, now); !ok || p.Source != streamSource {
			t.Fatalf("missing stream comparison: %+v", p)
		}
		expired := streamTime.Add(36 * time.Minute)
		if cat.Snapshot(expired).Status != "delayed" {
			t.Fatal("receipt time extended stream validity")
		}
		if _, ok := cat.CurrentPosition("R09", expired, expired); ok {
			t.Fatal("expired stream enabled integrity checks")
		}
	}
	now = midnight.Add(rolloverWindow)
	c.refresh(context.Background(), log, &state, now)
	if s := c.Snapshot(now); s.Status != "current" || s.Product != mergedProduct || s.GeneratedAt != nil || s.Source != Source {
		t.Fatal(s)
	}
	if p, ok := c.CurrentPosition("R09", now, now); !ok || p.Source != Source {
		t.Fatalf("missing merged comparison: %+v", p)
	}
}

func TestStreamRequiresValidGenerationTime(t *testing.T) {
	makeFile := rolloverFile(t)
	now := time.Date(2025, 1, 1, 0, 12, 0, 0, time.UTC)
	good := makeFile(now, now)
	header := strings.Split(good, "\n")[1]
	for name, body := range map[string]string{
		"previous day": makeFile(now, now.Add(-15*time.Minute)),
		"future":       makeFile(now, now.Add(time.Minute)),
		"missing":      strings.Replace(good, "PGM / RUN BY / DATE", "COMMENT", 1),
		"malformed":    strings.Replace(good, "001200 UTC", "bad-time!!", 1),
		"duplicate":    strings.Replace(good, header, header+"\n"+header, 1),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeNavigation(w, body) }))
			defer server.Close()
			c := New("", 18)
			c.root = server.URL
			if err := c.fetchProduct(context.Background(), streamProduct, now, now); err == nil {
				t.Fatal("accepted invalid stream generation time")
			}
			if s := c.Snapshot(now); s.Status != "unavailable" || len(s.Satellites) != 0 {
				t.Fatalf("bad data reached catalogue: %+v", s)
			}
		})
	}
}

func TestPublicationGraceDoesNotHideFailures(t *testing.T) {
	for _, tc := range []struct {
		hour, status int
		empty        bool
	}{
		{0, 503, false}, {0, 404, true}, {2, 404, false},
	} {
		t.Run(fmt.Sprintf("hour-%d-status-%d-empty-%v", tc.hour, tc.status, tc.empty), func(t *testing.T) {
			product := rolloverFile(t)
			now := time.Date(2025, 1, 1, tc.hour, 10, 0, 0, time.UTC)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tc.empty && strings.HasPrefix(r.URL.Path, "/2024/366/") {
					epoch := now.Add(-3 * time.Hour)
					writeNavigation(w, product(epoch, epoch))
					return
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			c := New("", 18)
			c.root = server.URL
			var buf bytes.Buffer
			c.refresh(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), &refreshState{}, now)
			if !strings.Contains(buf.String(), "WARN") || !strings.Contains(buf.String(), "map orbit reference unavailable") {
				t.Fatal(buf.String())
			}
		})
	}
}

func TestMissingMergedProductUsesFreshStreamOnly(t *testing.T) {
	product := rolloverFile(t)
	now := time.Date(2025, 1, 2, 12, 12, 0, 0, time.UTC)
	generated := now.Add(-10 * time.Minute)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, mergedProduct) {
			http.NotFound(w, r)
			return
		}
		writeNavigation(w, product(now, generated))
	}))
	defer server.Close()
	state := refreshState{day: now.Format(time.DateOnly), seeded: true}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	c := New("", 18)
	c.root = server.URL
	c.refresh(context.Background(), log, &state, now)
	if s := c.Snapshot(now); s.Product != streamProduct || s.Status != "current" {
		t.Fatal(s)
	}
	// An old file that is still downloadable cannot reset the freshness timer.
	later := now.Add(26 * time.Minute)
	c.refresh(context.Background(), log, &state, later)
	if s := c.Snapshot(later); s.Status != "delayed" || !s.FetchedAt.Equal(now) {
		t.Fatal(s)
	}
	if !strings.Contains(buf.String(), "WARN") {
		t.Fatal("stale stream went unnoticed")
	}
}

func TestMergedOrbitWinsSameEpochRegardlessOfArrivalOrder(t *testing.T) {
	orbits, err := parseRINEX(strings.NewReader(fixture(t)), 18)
	if err != nil {
		t.Fatal(err)
	}
	merged := orbits["G05"].orbitRecord
	stream := merged
	stream.Stream = true
	for _, pair := range [][2]orbitRecord{{merged, stream}, {stream, merged}} {
		var series orbit
		series.add(pair[0])
		series.add(pair[1])
		if series.orbitRecord != merged || len(series.Previous) != 0 {
			t.Fatal("inconsistent provenance for matching epochs")
		}
	}
}
