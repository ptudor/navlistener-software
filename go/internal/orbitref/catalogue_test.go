package orbitref

import (
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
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
