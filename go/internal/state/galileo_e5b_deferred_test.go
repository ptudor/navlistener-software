package state

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// TestGalileoE5bINAVIsTrackedDeferral : E5b I/NAV pages (u-blox sigId 5/6)
// are carried raw and counted under their own label — never decoded into SV
// state, and never confused with the E1-B entry or the generic "unsupported"
// bucket. A page that passes the I/NAV check is reception evidence all the
// same: it gives the station the E5b capability and the satellite a
// reception-only E5b row, as a Septentrio receiver's verified E5b page does.
// The same CRC-valid word set on sigId 0 still produces the E1-B entry, so the
// guard is keyed on the signal, not the payload.
func TestGalileoE5bINAVIsTrackedDeferral(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	deferred := metrics.DecodeErrorsTotal.WithLabelValues("2", "gal_e5b_deferred")
	unsupported := metrics.DecodeErrorsTotal.WithLabelValues("2", "unsupported")
	for _, sig := range []int{5, 6} {
		s := New(1)
		d0, u0 := testutil.ToFloat64(deferred), testutil.ToFloat64(unsupported)
		for wt := 1; wt <= 5; wt++ {
			// A push frame is admitted to live state only with the observer's own stamp.
			s.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: 12, SigID: sig, Source: "obs-e5b", Recv: now, RecvLocal: now, RecvStamped: true, Words: inavWordN(wt, 12, 40, nil)})
		}
		if got := testutil.ToFloat64(deferred) - d0; got != 5 {
			t.Fatalf("sigId %d: gal_e5b_deferred delta = %v, want 5", sig, got)
		}
		if got := testutil.ToFloat64(unsupported) - u0; got != 0 {
			t.Fatalf("sigId %d: unsupported delta = %v, want 0", sig, got)
		}
		svs := s.FeedSVs(now)
		for _, key := range []string{"E12@0", "E12@6"} {
			if _, has := svs[key]; has {
				t.Fatalf("sigId %d: %s served from a deferred E5b page", sig, key)
			}
		}
		// Reception only: the E5b row has no health, issue of data, position or OSNMA,
		// and nothing reaches the detector.
		row, has := svs["E12@5"]
		if !has || len(svs) != 1 || row.HealthCode != 0 || row.IOD != nil || row.XM != nil || row.Osnma != nil || row.Conf != 0 {
			t.Fatalf("sigId %d: E5b reception row = %+v (%v) of %d rows", sig, row, has, len(svs))
		}
		if decoded := s.DecodedSVs(now); len(decoded) != 0 {
			t.Fatalf("sigId %d: undecoded E5b pages reached the detector: %+v", sig, decoded)
		}
		// The capability is E5b in the canonical space (2:5 for either component), never E1.
		caps := s.FeedStationCapabilities(now)["obs-e5b"]
		if len(caps) != 1 || caps[0].Gnss != 2 || caps[0].Sig != 5 || caps[0].Count != 5 {
			t.Fatalf("sigId %d: capabilities = %+v, want five pages on 2:5", sig, caps)
		}
		// A page that fails its CRC is still counted as E5b traffic and proves nothing.
		damaged := inavWordN(1, 12, 40, nil)
		damaged[2] ^= 1 << 9
		s.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: 13, SigID: sig, Source: "obs-e5b", Recv: now, RecvLocal: now, RecvStamped: true, Words: damaged})
		if _, has := s.FeedSVs(now)["E13@5"]; has || s.FeedStationCapabilities(now)["obs-e5b"][0].Count != 5 {
			t.Fatalf("sigId %d: a page with a bad CRC counted as reception", sig)
		}
		if got := testutil.ToFloat64(deferred) - d0; got != 6 {
			t.Fatalf("sigId %d: gal_e5b_deferred delta = %v after the damaged page, want 6", sig, got)
		}
	}
	// Control: the identical pages on E1-B (sigId 0) still decode to the E1 entry.
	s := New(1)
	for wt := 1; wt <= 5; wt++ {
		s.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: 12, SigID: 0, Source: "obs-e1", Recv: now, RecvLocal: now, Words: inavWordN(wt, 12, 40, nil)})
	}
	if _, has := s.FeedSVs(now)["E12@0"]; !has {
		t.Fatal("control: E1-B pages no longer produce E12@0")
	}
}
