package orbitref

import (
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ptudor/gnss"
)

func TestFetchKeepsLastGoodRosterAndCache(t *testing.T) {
	body := fixture(t)
	status := 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		z := gzip.NewWriter(w)
		_, _ = z.Write([]byte(body))
		_ = z.Close()
	}))
	defer server.Close()
	at := time.Date(2024, 1, 10, 13, 0, 0, 0, time.UTC)
	c := New(filepath.Join(t.TempDir(), "reference.json"), 18)
	c.root = server.URL
	if err := c.fetch(context.Background(), at, at); err != nil {
		t.Fatal(err)
	}
	// A later, smaller valid reference cannot erase satellites previously seen.
	body = body[:strings.Index(body, "E21 2024")]
	if err := c.fetch(context.Background(), at, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	status = 503
	if err := c.fetch(context.Background(), at, at.Add(2*time.Minute)); err == nil {
		t.Fatal("accepted HTTP error")
	}
	if len(c.Snapshot(at).Satellites) != 5 {
		t.Fatal("download failure/shrink erased roster")
	}
	status, body = 200, "broken"
	if err := c.fetch(context.Background(), at, at.Add(3*time.Minute)); err == nil {
		t.Fatal("accepted corrupt reference")
	}
	restored := New(c.cachePath, 18)
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	if len(restored.Snapshot(at.Add(24*time.Hour)).Satellites) != 5 {
		t.Fatal("restart erased reference identities")
	}
}

func TestCurrentPositionRefusesDelayedAndCoastedReference(t *testing.T) {
	at := time.Date(2024, 1, 10, 13, 0, 0, 0, time.UTC)
	c := New("", 18)
	orbits, err := parseRINEX(strings.NewReader(fixture(t)), 18)
	if err != nil {
		t.Fatal(err)
	}
	c.data = diskCatalogue{FetchedAt: at, Orbits: orbits}

	// The fixture keeps each satellite's newest record, and only some of those
	// cover the test epoch. Every satellite that is current is checked, in name
	// order: taking whichever one the map yielded first made this test fail
	// whenever that satellite's record did not cover the epoch.
	names := make([]string, 0, len(c.data.Orbits))
	for name := range c.data.Orbits {
		names = append(names, name)
	}
	sort.Strings(names)
	current := 0
	for _, name := range names {
		sv, ok := c.CurrentPosition(name, at, at)
		if !ok {
			continue
		}
		current++
		if sv.Position == nil || sv.Extrapolated {
			t.Fatalf("%s: current position = %+v", name, sv)
		}
		if _, ok := c.CurrentPosition(name, at.Add(36*time.Minute), at); ok {
			t.Fatalf("%s: delayed reference was admitted to the integrity comparison", name)
		}
		if _, ok := c.CurrentPosition(name, at, at.Add(time.Second)); ok {
			t.Fatalf("%s: future observation epoch was admitted", name)
		}
	}
	if current == 0 {
		t.Fatal("fixture has no reference orbit that is current at the test epoch")
	}
	t.Logf("%d of %d fixture orbits are current at the test epoch", current, len(names))
}

func TestOrbitCacheIdentities(t *testing.T) {
	base, err := parseRINEX(strings.NewReader(fixture(t)), 18)
	if err != nil {
		t.Fatal(err)
	}
	c := New(filepath.Join(t.TempDir(), "orbits.json"), 18)
	for _, sample := range base {
		for n := 1; n <= slotLimits[sample.GNSS]; n++ {
			o := sample
			o.Name = fmt.Sprintf("%c%02d", sample.Name[0], n)
			if o.GNSS == gnss.GLONASS {
				o.GLO.Slot = n
			} else {
				o.Kepler.SVID = n
			}
			c.data.Orbits[o.Name] = o
		}
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	restored := New(c.cachePath, 18)
	if err := restored.load(); err != nil || len(restored.data.Orbits) != 165 {
		t.Fatalf("full roster %d: %v", len(restored.data.Orbits), err)
	}
	f, err := os.OpenFile(c.cachePath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(" {}"); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if restored.load() == nil {
		t.Fatal("trailing JSON")
	}
	for _, name := range []string{"G00", "G33", "G+1", "E37", "R25", "J11", "C64", "G04", "R08", "wrong constellation"} {
		o := base["G05"]
		if name[0] == 'R' {
			o = base["R09"]
		}
		if name == "wrong constellation" {
			o.Kepler.ID = gnss.Galileo
		} else {
			o.Name = name
		}
		c.data.Orbits = map[string]orbit{o.Name: o}
		if err := c.save(); err != nil {
			t.Fatal(err)
		}
		if restored.load() == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

func TestOrbitFitOverlap(t *testing.T) {
	text := fixture(t)
	header := text[:strings.Index(text, "G05 2024")]
	older := text[strings.Index(text, "R09 2024"):]
	future := strings.Replace(older, "12 15 00", "12 40 00", 1)
	now := time.Date(2024, 1, 10, 12, 20, 0, 0, time.UTC)
	for _, parts := range [][]string{{older + future}, {future + older}, {older, future}, {future, older}} {
		c := New(filepath.Join(t.TempDir(), "orbits.json"), 18)
		for _, part := range parts {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				z := gzip.NewWriter(w)
				_, _ = z.Write([]byte(header + part))
				_ = z.Close()
			}))
			c.root = server.URL
			err := c.fetch(context.Background(), now, now)
			server.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		restored := New(c.cachePath, 18)
		if err := restored.load(); err != nil {
			t.Fatal(err)
		}
		for _, cat := range []*Catalogue{c, restored} {
			if _, ok := cat.data.Orbits["R09"].position(now); !ok {
				t.Fatal("future epoch hid the active orbit")
			}
			for _, mins := range []int{0, 4, 5, 7} {
				at := now.Add(time.Duration(mins) * time.Minute)
				want := now.Add(-5 * time.Minute)
				if mins >= 5 {
					want = now.Add(20 * time.Minute)
				}
				sv, ok := cat.CurrentPosition("R09", now.Add(10*time.Minute), at)
				if !ok || !sv.Epoch.Equal(want) {
					t.Fatalf("at %v: %v %+v", at, ok, sv)
				}
				mapped := cat.Snapshot(at).Satellites[0]
				if mapped.Position == nil || mapped.Extrapolated || !mapped.Epoch.Equal(want) {
					t.Fatal(mapped)
				}
			}
			if _, ok := cat.CurrentPosition("R09", now, now.Add(-21*time.Minute)); ok {
				t.Fatal("outside all fits")
			}
		}
	}
}

func TestOrbitCandidateOrderAndLimit(t *testing.T) {
	all, err := parseRINEX(strings.NewReader(fixture(t)), 18)
	if err != nil {
		t.Fatal(err)
	}
	a := all["R09"].orbitRecord
	b := a
	b.GLO.X += 0.1
	first, second := orbit{orbitRecord: a}, orbit{orbitRecord: b}
	first.add(b)
	second.add(a)
	if first.orbitRecord != second.orbitRecord || len(first.Previous) != 0 {
		t.Fatal("order-dependent duplicate")
	}
	for i := 1; i <= 2*maxCandidates; i++ {
		a.Epoch = a.Epoch.Add(time.Minute)
		first.add(a)
	}
	if len(first.Previous) != maxCandidates-1 || !first.Epoch.Equal(a.Epoch) {
		t.Fatal("unbounded history")
	}
}

func TestBootstrapCannotRefreshCurrentProduct(t *testing.T) {
	text := fixture(t)
	header := text[:strings.Index(text, "G05 2024")]
	record := text[strings.Index(text, "R09 2024"):]
	product := func(stamp string) string { return header + strings.Replace(record, "2024 01 10 12 15 00", stamp, 1) }
	for _, midnight := range []bool{false, true} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("midnight=%t/cache=%t", midnight, cached), func(t *testing.T) {
				now := time.Date(2024, 1, 11, 12, 20, 0, 0, time.UTC)
				yesterday, today := "2024 01 10 12 15 00", "2024 01 11 12 15 00"
				if midnight {
					now = time.Date(2024, 1, 11, 0, 1, 0, 0, time.UTC)
					yesterday, today = "2024 01 10 23 55 00", "2024 01 11 00 00 00"
				}
				prev := now.AddDate(0, 0, -1)
				var failed atomic.Bool
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					stamp := yesterday
					if strings.Contains(r.URL.Path, "/011/") {
						if failed.Load() {
							http.Error(w, "unavailable", 503)
							return
						}
						stamp = today
					}
					z := gzip.NewWriter(w)
					_, _ = z.Write([]byte(product(stamp)))
					_ = z.Close()
				}))
				defer server.Close()
				c := New(filepath.Join(t.TempDir(), "cache.json"), 18)
				c.root = server.URL
				ctx := context.Background()
				var original time.Time
				if cached {
					// Yesterday's genuine success may be only minutes old.
					// At midday keep a newer but no longer fresh current-day cache.
					original = now.Add(-45 * time.Minute)
					if midnight {
						original = now.Add(-2 * time.Minute)
					}
					if err := c.fetch(ctx, original, original); err != nil {
						t.Fatal(err)
					}
					c = New(c.cachePath, 18)
					c.root = server.URL
					if err := c.load(); err != nil {
						t.Fatal(err)
					}
				}
				failed.Store(true)
				if err := c.fetch(ctx, prev, now); err != nil {
					t.Fatal(err)
				}
				if err := c.fetch(ctx, now, now); err == nil {
					t.Fatal("current request succeeded")
				}
				s := c.Snapshot(now)
				if s.Status != "delayed" || len(s.Satellites) != 1 || s.Satellites[0].Position == nil ||
					s.Satellites[0].Extrapolated != (!midnight && !cached) {
					t.Fatalf("bootstrap %+v", s)
				}
				if cached {
					if s.FetchedAt == nil || !s.FetchedAt.Equal(original) || s.SourceDay != original.Format(time.DateOnly) {
						t.Fatal(s)
					}
				} else if s.FetchedAt != nil || s.SourceDay != "" {
					t.Fatal(s)
				}
				if _, ok := c.CurrentPosition("R09", now, now); ok {
					t.Fatal("bootstrap enabled comparison")
				}
				failed.Store(false)
				if err := c.fetch(ctx, now, now); err != nil {
					t.Fatal(err)
				}
				if err := c.fetch(ctx, prev, now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				restored := New(c.cachePath, 18)
				if err := restored.load(); err != nil {
					t.Fatal(err)
				}
				s = restored.Snapshot(now)
				if s.Status != "current" || s.SourceDay != "2024-01-11" || s.FetchedAt == nil || !s.FetchedAt.Equal(now) {
					t.Fatal(s)
				}
				if _, ok := restored.CurrentPosition("R09", now, now); !ok {
					t.Fatal("missing recovered comparison")
				}
			})
		}
	}
}

func TestLegacyCacheKeepsGeometryWithoutClaimingFreshness(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "legacy.json"), 18)
	at := time.Date(2024, 1, 10, 12, 15, 0, 0, time.UTC)
	orbits, err := parseRINEX(strings.NewReader(fixture(t)), 18)
	if err != nil {
		t.Fatal(err)
	}
	old := orbits["R09"]
	old.GLO.Slot = 0
	c.data = diskCatalogue{FetchedAt: at, Orbits: map[string]orbit{"R09": old}}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	if err := c.load(); err != nil {
		t.Fatal(err)
	}
	s := c.Snapshot(at)
	if s.Status != "delayed" || s.FetchedAt != nil || s.Satellites[0].Position == nil {
		t.Fatal(s)
	}
	if _, ok := c.CurrentPosition("R09", at, at); ok {
		t.Fatal("legacy cache enabled comparison")
	}
}
