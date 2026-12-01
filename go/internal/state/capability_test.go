package state

import (
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/ingest"
)

// navFrame is a genuinely decodable nav RawFrame for capability tests. // recordCapability now runs only after a successful decode, so a placeholder
// Words payload (which every constellation's decoder rejects as too short) can
// no longer stand in here -- each constellation needs a real single-subframe
// payload, reusing the builders the constellation-specific tests already have.
func navFrame(source string, g gnss.GNSSID, sig int, recv time.Time) *ingest.RawFrame {
	var words []uint32
	switch g {
	case gnss.BeiDou:
		buf := make([]byte, 28) // 224 bits
		setAbsBits(buf, 15, 3, 1)
		words = bdsD1Words(buf)
	case gnss.GLONASS:
		words = glonassStringWords(1, 0, 0, 0, 0, 0)
	default: // gnss.GPS (and any other word-1-style constellation these tests use)
		words = sf1Words(0)
	}
	// svId 7 is inside every constellation's envelope (GPS 1..32, BeiDou
	// 1..63, GLONASS slots 1..24); a zero svId is rejected at the Apply gate
	// before any decoder runs.
	return &ingest.RawFrame{Source: source, GnssID: g, SvID: 7, SigID: sig, Recv: recv, Words: words}
}

// TestCapabilityFingerprint records nav frames from two stations across several signals and
// checks the fingerprint tracks the (gnss, sig) set, counts, and first/last-seen per station.
func TestCapabilityFingerprint(t *testing.T) {
	s := New(4)
	t0 := time.Unix(1_700_000_000, 0)

	// station A: GPS L1 (twice), Galileo E1-B I/NAV, Galileo E5a F/NAV
	s.recordCapability(&ingest.RawFrame{Source: "obsA"}, gnss.GPS, 0, t0)
	s.recordCapability(&ingest.RawFrame{Source: "obsA"}, gnss.GPS, 0, t0.Add(30*time.Second))
	s.recordCapability(&ingest.RawFrame{Source: "obsA"}, gnss.Galileo, 0, t0.Add(time.Second))
	s.recordCapability(&ingest.RawFrame{Source: "obsA"}, gnss.Galileo, 3, t0.Add(2*time.Second))
	// station B: GLONASS L1OF only
	s.recordCapability(&ingest.RawFrame{Source: "obsB"}, gnss.GLONASS, 0, t0)

	caps := s.FeedStationCapabilities(t0.Add(time.Minute))

	a := caps["obsA"]
	if len(a) != 3 {
		t.Fatalf("obsA capabilities = %+v, want 3 signals", a)
	}
	// sorted by (gnss, sig): GPS(0,0), Galileo(2,0), Galileo(2,3)
	if a[0].Gnss != int(gnss.GPS) || a[0].Sig != 0 || a[0].Count != 2 {
		t.Errorf("obsA[0] = %+v, want GPS L1 count 2", a[0])
	}
	if a[0].LastSeen != t0.Add(30*time.Second).Unix() || a[0].FirstSeen != t0.Unix() {
		t.Errorf("obsA[0] seen window = first %d last %d", a[0].FirstSeen, a[0].LastSeen)
	}
	if a[1].Gnss != int(gnss.Galileo) || a[1].Sig != 0 {
		t.Errorf("obsA[1] = %+v, want Galileo I/NAV", a[1])
	}
	if a[2].Gnss != int(gnss.Galileo) || a[2].Sig != 3 {
		t.Errorf("obsA[2] = %+v, want Galileo F/NAV", a[2])
	}

	if b := caps["obsB"]; len(b) != 1 || b[0].Gnss != int(gnss.GLONASS) {
		t.Errorf("obsB capabilities = %+v, want just GLONASS", b)
	}
}

// TestCapabilityReports checks the detector read model: it unions stations that have an
// observed fingerprint with stations that only carry a declared set, and attaches the station's
// last-seen and both signal sets.
func TestCapabilityReports(t *testing.T) {
	s := New(4)
	t0 := time.Unix(1_700_000_000, 0)
	s.SetDeclaredCapabilities(map[string][]CapSignal{
		"obsA": {{Gnss: 0, Sig: 0}, {Gnss: 2, Sig: 3}},
		"obsC": {{Gnss: 6, Sig: 0}}, // declared but never observed
	})
	// obsA produces GPS L1; obsB (no declaration) produces GLONASS.
	s.recordCapability(&ingest.RawFrame{Source: "obsA"}, gnss.GPS, 0, t0)
	s.recordCapability(&ingest.RawFrame{Source: "obsB"}, gnss.GLONASS, 0, t0.Add(time.Second))

	reps := s.FeedCapabilityReports(t0.Add(time.Minute))
	if len(reps) != 3 {
		t.Fatalf("reports = %d stations, want 3 (obsA, obsB, obsC)", len(reps))
	}
	a := reps["obsA"]
	if a.StationLastSeen != t0.Unix() || len(a.Observed) != 1 || len(a.Declared) != 2 {
		t.Errorf("obsA report = %+v", a)
	}
	if b := reps["obsB"]; len(b.Observed) != 1 || b.Declared != nil {
		t.Errorf("obsB report = %+v, want observed-only", b)
	}
	c := reps["obsC"]
	if c.StationLastSeen != 0 || len(c.Observed) != 0 || len(c.Declared) != 1 {
		t.Errorf("obsC report = %+v, want declared-only with no observations", c)
	}
}

// TestCapabilityFromApply confirms Apply records capability from a nav frame but NOT from
// station RF telemetry (which has no per-signal identity).
func TestCapabilityFromApply(t *testing.T) {
	s := New(2)
	now := time.Unix(1_700_000_000, 0)

	s.Apply(navFrame("obs1", gnss.BeiDou, 0, now))
	// RF telemetry from the same station must not forge a (gnss=0, sig=0) capability.
	s.Apply(&ingest.RawFrame{Source: "obs1", Recv: now, RF: &ingest.RawRF{
		Bands: []ingest.RFBand{{Block: 0, AGC: 3000}},
	}})

	caps := s.FeedStationCapabilities(now)["obs1"]
	if len(caps) != 1 || caps[0].Gnss != int(gnss.BeiDou) || caps[0].Sig != 0 {
		t.Fatalf("obs1 capabilities = %+v, want only BeiDou B1I from the nav frame", caps)
	}
}

// TestCapabilityNotRecordedOnDecodeFailure guards the capability
// fingerprint is defined as decoded-nav-frame evidence and is durable by
// design, so a garbage/mis-tagged Words payload that fails to decode must not
// install a fingerprint entry -- a feeder bug or corrupt stream must not be
// able to permanently mark a capability that can later arm capability_impossible
// or a forever-repeating capability_signal_lost for a signal never really
// tracked.
func TestCapabilityNotRecordedOnDecodeFailure(t *testing.T) {
	s := New(2)
	now := time.Unix(1_700_000_000, 0)

	// One word is too short for every constellation's decoder (all require
	// several words for a full subframe/string) -- garbage-Words evidence that
	// must never reach the fingerprint.
	s.Apply(&ingest.RawFrame{Source: "obsBad", GnssID: gnss.GPS, SigID: 0, Recv: now, Words: []uint32{0}})
	s.Apply(&ingest.RawFrame{Source: "obsBad", GnssID: gnss.BeiDou, SigID: 0, Recv: now, Words: []uint32{0}})
	s.Apply(&ingest.RawFrame{Source: "obsBad", GnssID: gnss.GLONASS, SigID: 0, Recv: now, Words: []uint32{0}})

	if caps := s.FeedStationCapabilities(now)["obsBad"]; len(caps) != 0 {
		t.Errorf("capabilities = %+v, want none -- decode failed for every frame", caps)
	}
	if reps := s.FeedCapabilityReports(now); len(reps["obsBad"].Observed) != 0 {
		t.Errorf("capability report = %+v, want no observed entry for obsBad", reps["obsBad"])
	}

	// A genuine, decodable frame from the same source afterward must still
	// record normally -- the guard only blocks failed decodes, not the source.
	s.Apply(navFrame("obsBad", gnss.GPS, 0, now))
	if caps := s.FeedStationCapabilities(now)["obsBad"]; len(caps) != 1 || caps[0].Gnss != int(gnss.GPS) {
		t.Errorf("capabilities after a real frame = %+v, want GPS L1 recorded", caps)
	}
}

// TestFeedGlobalTotalLiveReceivers guards total_live_receivers was declared
// in the contract but never populated (always 0). It must count distinct stations
// seen recently via either a nav frame (the capability fingerprint) or RF
// telemetry, excluding ones that have gone quiet past liveReceiverWindow.
func TestFeedGlobalTotalLiveReceivers(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)

	s.Apply(navFrame("obsA", gnss.GPS, 0, now))                            // nav-frame station
	s.Apply(&ingest.RawFrame{Source: "obsB", Recv: now, RF: &ingest.RawRF{ // RF-only station
		Bands: []ingest.RFBand{{Block: 0, AGC: 3000}},
	}})
	s.Apply(navFrame("obsC", gnss.GLONASS, 0, now.Add(-time.Hour))) // long gone quiet

	if got := s.FeedGlobal(now).TotalLiveReceivers; got != 2 {
		t.Errorf("total_live_receivers = %d, want 2 (obsA nav + obsB RF; obsC is stale)", got)
	}

	// obsC comes back inside the window: now 3.
	s.Apply(navFrame("obsC", gnss.GLONASS, 0, now))
	if got := s.FeedGlobal(now).TotalLiveReceivers; got != 3 {
		t.Errorf("total_live_receivers = %d, want 3 after obsC reports again", got)
	}

	// A station reporting both a nav frame and RF telemetry counts once, not twice.
	s.Apply(&ingest.RawFrame{Source: "obsA", Recv: now, RF: &ingest.RawRF{
		Bands: []ingest.RFBand{{Block: 0, AGC: 2900}},
	}})
	if got := s.FeedGlobal(now).TotalLiveReceivers; got != 3 {
		t.Errorf("total_live_receivers = %d, want 3 (obsA counted once across both sources)", got)
	}
}

func TestDeclaredCapabilitiesCanArriveFromAuthenticatedContext(t *testing.T) {
	s := New(1)
	s.SetDeclaredCapabilitiesFor("observer-a", []CapSignal{{Gnss: 2, Sig: 3}, {Gnss: 0, Sig: 0}})
	report := s.FeedCapabilityReports(time.Now())["observer-a"]
	if len(report.Declared) != 2 || report.Declared[0] != (CapSignal{Gnss: 0, Sig: 0}) {
		t.Fatalf("dynamic declaration = %+v", report.Declared)
	}
	report.Declared[0].Sig = 99
	again := s.FeedCapabilityReports(time.Now())["observer-a"]
	if again.Declared[0].Sig != 0 {
		t.Fatal("declared capability read aliased live authorization state")
	}
}

// TestCapabilityFingerprintIsCanonical: a real receiver tags Galileo E1-B I/NAV
// pages as sigId 1 and GPS L2 CM CNAV as sigId 4, while the declared set names
// the signals by their canonical primary tag ("2:0", "0:3"). The fingerprint
// must record the canonical tuple so the declared comparison finds neither an
// "unexpected" (2,1) — a false capability_impossible — nor a forever-"missing" 2:0.
func TestCapabilityFingerprintIsCanonical(t *testing.T) {
	s := New(4)
	t0 := time.Unix(1_700_000_000, 0)
	const source = "obs-canonical"
	// The declaration may itself use the alias spelling; it is stored canonically.
	s.SetDeclaredCapabilitiesFor(source, []CapSignal{{Gnss: 2, Sig: 1}, {Gnss: 0, Sig: 3}, {Gnss: 2, Sig: 0}})

	// A CRC-valid I/NAV word 1 on the E1-B tag, and a CRC-valid CNAV MT10 on the L2 CM tag.
	s.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: 23, SigID: 1, Source: source, Recv: t0, Words: inavWordN(1, 23, 3, nil)})
	s.Apply(&ingest.RawFrame{GnssID: gnss.GPS, SvID: 5, SigID: 4, Source: source, Recv: t0, Words: cnavMT10(5, 2288, 0, 2, 400)})

	rep := s.FeedCapabilityReports(t0.Add(time.Second))[source]
	if len(rep.Observed) != 2 || rep.Observed[0].Gnss != 0 || rep.Observed[0].Sig != 3 ||
		rep.Observed[1].Gnss != 2 || rep.Observed[1].Sig != 0 {
		t.Fatalf("observed = %+v, want exactly (0,3) and (2,0)", rep.Observed)
	}
	if len(rep.Declared) != 2 || rep.Declared[0] != (CapSignal{Gnss: 0, Sig: 3}) || rep.Declared[1] != (CapSignal{Gnss: 2, Sig: 0}) {
		t.Fatalf("declared = %+v, want the alias collapsed into the canonical (0,3), (2,0)", rep.Declared)
	}
	if unexpected, missing := CapabilityDiff(rep.Observed, rep.Declared); unexpected != nil || missing != nil {
		t.Fatalf("CapabilityDiff = unexpected %+v, missing %+v, want nil/nil", unexpected, missing)
	}

	// The startup installer canonicalizes the same way, and GLONASS L1OF/L2OF
	// remain two declarations.
	s.SetDeclaredCapabilities(map[string][]CapSignal{"glo": {{Gnss: 6, Sig: 2}, {Gnss: 6, Sig: 0}, {Gnss: 2, Sig: 1}}})
	if decl := s.FeedCapabilityReports(t0)["glo"].Declared; len(decl) != 3 ||
		decl[0] != (CapSignal{Gnss: 2, Sig: 0}) || decl[1] != (CapSignal{Gnss: 6, Sig: 0}) || decl[2] != (CapSignal{Gnss: 6, Sig: 2}) {
		t.Fatalf("installed declaration = %+v, want (2,0), (6,0), (6,2)", decl)
	}
}

// TestCapabilityCountsEachFrameOnce: a feeder that reconnects sends again every
// record past its last acknowledgement, in the same session and with the same
// sequences. Those frames are applied again and must not be counted again.
func TestCapabilityCountsEachFrameOnce(t *testing.T) {
	s := New(1)
	now := time.Now()
	deliver := func(session string, seqs ...uint64) {
		for _, seq := range seqs {
			f := navFrame("obs", gnss.GPS, 0, now)
			f.Session, f.Seq, f.HasSeq = session, seq, true
			s.Apply(f)
		}
	}
	count := func() uint64 { return s.FeedStationCapabilities(now)["obs"][0].Count }
	deliver("boot-1", 5, 6, 7)
	deliver("boot-1", 6, 7, 8) // reconnect: 6 and 7 again, then one new frame
	if got := count(); got != 4 {
		t.Fatalf("after a replay of two frames count = %d, want 4", got)
	}
	deliver("boot-2", 0, 1) // a restarted feeder numbers from zero in a new session
	if got := count(); got != 6 {
		t.Fatalf("after a new session count = %d, want 6", got)
	}
	s.Apply(navFrame("obs", gnss.GPS, 0, now)) // a dial frame has no sequence
	s.Apply(navFrame("obs", gnss.GPS, 0, now))
	if got := count(); got != 8 {
		t.Fatalf("unsequenced frames count = %d, want 8", got)
	}
}
