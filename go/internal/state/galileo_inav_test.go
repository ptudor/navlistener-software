package state

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// inavContentWords packs a 128-bit I/NAV nav-word content blob into the raw
// 8-word (256-bit) even+odd page DecodeGalileoINAV reads: content[0:112) at
// page bit 2 (even data), content[112:128) at page bit 130 (odd data), the odd
// part's Even/Odd flag (page bit 128) set to 1, CRC stamped. Mirrors the
// gnss/frame test builder — the state tests exercise dispatch/fold-in wiring,
// not field offsets (those are covered by the frame unit tests).
func inavContentWords(content []byte) []uint32 {
	page := make([]byte, 32)
	page[16] = 0x80 // odd-part Even/Odd flag, page bit 128 (regression fix gate)
	cp := func(dstOff, srcOff, n int) {
		for i := 0; i < n; i++ {
			sp := srcOff + i
			if content[sp>>3]&(1<<uint(7-(sp&7))) != 0 {
				dp := dstOff + i
				page[dp>>3] |= 1 << uint(7-(dp&7))
			}
		}
	}
	cp(2, 0, 112)
	cp(130, 112, 16)
	words := make([]uint32, 8)
	for i := 0; i < 8; i++ {
		words[i] = uint32(page[i*4])<<24 | uint32(page[i*4+1])<<16 | uint32(page[i*4+2])<<8 | uint32(page[i*4+3])
	}
	frame.StampGalileoINAVCRC(words)
	return words
}

// inavSetBits packs v's low n bits (MSB-first) at bit offset off of a 128-bit
// content blob.
func inavSetBits(content []byte, off int, v uint64, n int) {
	for i := 0; i < n; i++ {
		if v&(1<<uint(n-1-i)) != 0 {
			p := off + i
			content[p>>3] |= 1 << uint(7-(p&7))
		}
	}
}

// inavWordN builds a minimal I/NAV word of the given type with a matching
// IODnav (words 1–4; word type at bit 0, IODnav at bit 6 per GAL-OS-SIS-ICD-2.2
// Tables 42–45), with extra fields applied by mutate before packing. Word 4
// names its transmitter (SVID at bit 16, Table 45), which the state layer
// gates against the frame's svId; svid is ignored for every other word type.
func inavWordN(wordType, svid, iod int, mutate func(content []byte)) []uint32 {
	content := make([]byte, 16)
	inavSetBits(content, 0, uint64(wordType), 6)
	inavSetBits(content, 6, uint64(iod), 10)
	if wordType == 4 {
		inavSetBits(content, 16, uint64(svid), 6)
	}
	if mutate != nil {
		mutate(content)
	}
	return inavContentWords(content)
}

func galileoFrame(svid int, words []uint32, recv time.Time) *ingest.RawFrame {
	return &ingest.RawFrame{GnssID: gnss.Galileo, SvID: svid, SigID: 0, Source: "obs-inav", Recv: recv, Words: words}
}

// TestApplyGalileoINAVWord4SVIDMismatchDropped: word type 4 carries the
// transmitting SVID inside the CRC-protected word (GAL-OS-SIS-ICD-2.2 Table
// 45) while the frame's svId is receiver metadata outside it. A CRC-valid word
// 4 from SV 7 tagged svId 14 must be dropped before buffering and before the
// capability fingerprint (counted under prn_mismatch), so SV 7's Cic/Cis and
// clock can never assemble into E14@0; the genuine word 4 then completes the set.
func TestApplyGalileoINAVWord4SVIDMismatchDropped(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod, source = 14, 9, "obs-mislabeled"
	counter := metrics.DecodeErrorsTotal.WithLabelValues("2", "prn_mismatch")
	decoded := metrics.DecodeTotal.WithLabelValues("2", "inav")

	for _, wt := range []int{1, 2, 3} {
		s.Apply(galileoFrame(svid, inavWordN(wt, svid, iod, nil), now))
	}
	before, decodedBefore := testutil.ToFloat64(counter), testutil.ToFloat64(decoded)
	foreign := galileoFrame(svid, inavWordN(4, 7, iod, nil), now) // SV 7's word 4 under svId 14
	foreign.Source = source
	s.Apply(foreign)
	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Fatalf("prn_mismatch delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(decoded) - decodedBefore; got != 0 {
		t.Errorf("inav DecodeTotal delta = %v, want 0 (a mis-attributed word is not a decode)", got)
	}
	if caps := s.FeedStationCapabilities(now)[source]; len(caps) != 0 {
		t.Errorf("mis-attributed word 4 recorded capability %+v, want none", caps)
	}
	key := Key{G: gnss.Galileo, Sv: svid, Sig: 0}
	if st := s.shardFor(key).m[key]; st == nil || st.galW[4] != nil || st.haveEph {
		t.Fatalf("foreign word 4 was buffered or assembled: %+v", st)
	}
	if _, ok := s.FeedSVs(now)["E14@0"]; ok {
		t.Fatal("E14@0 served from a set containing SV 7's word 4")
	}

	s.Apply(galileoFrame(svid, inavWordN(4, svid, iod, nil), now))
	if _, ok := s.FeedSVs(now)["E14@0"]; !ok {
		t.Fatal("genuine word 4 did not complete the E14@0 set")
	}
}

// TestFeedGalileoGSTWnMismatch guards the I/NAV word-5 GST WN — dead
// since its regression fix decode — must feed the regression fix broadcast-vs-receiver week
// gate ON THE GST AXIS (GST week = GPS week − 1024, regression fix): a correct
// broadcast serves wn_mismatch=false, a wrong-week broadcast (replay/SV time
// fault) serves true, and comparing on the wrong axis would fail both halves
// of this test at once. The F/NAV page-1 twin (closing the regression fix residual)
// runs the same gate on the independent @3 entry.
func TestFeedGalileoGSTWnMismatch(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	gstWeek, ok := gnsstime.WeekAt(gnsstime.SysGalileo, float64(now.Unix()), 18)
	if !ok {
		t.Fatal("WeekAt(SysGalileo) not ok")
	}
	// Sanity-pin the axis itself: GST week must be exactly 1024 behind GPS week.
	if gpsWeek, _ := gnsstime.WeekAt(gnsstime.SysGPS, float64(now.Unix()), 18); gstWeek != gpsWeek-1024 {
		t.Fatalf("GST week %d vs GPS week %d, want a 1024-week offset", gstWeek, gpsWeek)
	}

	word5 := func(wn int) []uint32 {
		return inavWordN(5, 0, 0, func(c []byte) {
			inavSetBits(c, 73, uint64(wn), 12) // GST WN (Table 46/69)
			inavSetBits(c, 85, 300000, 20)     // mid-week TOW, away from the rollover grace
		})
	}

	s := New(4)
	const svid = 23
	// FeedSVs publishes only entries with an assembled ephemeris; the check
	// itself rides word 5 alone.
	for _, wt := range []int{1, 2, 3, 4} {
		s.Apply(galileoFrame(svid, inavWordN(wt, svid, 3, nil), now))
	}
	s.Apply(galileoFrame(svid, word5(gstWeek&0xFFF), now))
	sv := s.FeedSVs(now)["E23@0"]
	if sv.WnMismatch == nil || *sv.WnMismatch {
		t.Fatalf("wn_mismatch = %v for the correct GST week %d, want present and false", sv.WnMismatch, gstWeek)
	}

	s.Apply(galileoFrame(svid, word5((gstWeek+5)&0xFFF), now))
	sv = s.FeedSVs(now)["E23@0"]
	if sv.WnMismatch == nil || !*sv.WnMismatch {
		t.Fatalf("wn_mismatch = %v for GST week %d (+5), want true", sv.WnMismatch, gstWeek+5)
	}

	// F/NAV @3: page 1 carries the same live GST WN (Table 30 @155).
	fnavP1 := func(wn int) []uint32 {
		buf := make([]byte, 32)
		setBits := func(off int, v uint64, n int) {
			for i := 0; i < n; i++ {
				if v&(1<<uint(n-1-i)) != 0 {
					p := off + i
					buf[p>>3] |= 1 << uint(7-(p&7))
				}
			}
		}
		setBits(0, 1, 6)
		setBits(6, svid, 6) // page 1 names its transmitter (Table 30)
		setBits(155, uint64(wn), 12)
		setBits(167, 300000, 20)
		words := make([]uint32, 8)
		for i := 0; i < 8; i++ {
			words[i] = uint32(buf[i*4])<<24 | uint32(buf[i*4+1])<<16 | uint32(buf[i*4+2])<<8 | uint32(buf[i*4+3])
		}
		frame.StampGalileoFNAVCRC(words)
		return words
	}
	s2 := New(4)
	s2.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: "obs-fnav", Recv: now, Words: fnavP1(gstWeek & 0xFFF)})
	// Page 1 alone assembles no ephemeris; read the shard state directly.
	key := Key{G: gnss.Galileo, Sv: svid, Sig: 3}
	st := s2.shardFor(key).m[key]
	if st == nil || !st.haveWN || st.wnMismatch {
		t.Fatalf("F/NAV correct GST week: haveWN/wnMismatch = %v/%v, want true/false", st != nil && st.haveWN, st != nil && st.wnMismatch)
	}
	s2.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: "obs-fnav", Recv: now, Words: fnavP1((gstWeek + 7) & 0xFFF)})
	if st = s2.shardFor(key).m[key]; !st.wnMismatch {
		t.Fatal("F/NAV wrong GST week (+7) not flagged")
	}
}

// TestApplyGalileoINAVAlertPageMetric guards an I/NAV alert page (a
// deliberate, reserved-content transmission mode, GAL-OS-SIS-ICD-2.2 §4.3.2
// Table 39) must count under its own inav_alert metric label — NOT the generic
// inav decode-error bucket — and surface only alert/reception evidence, never
// invented navigation health.
func TestApplyGalileoINAVAlertPageMetric(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid = 27

	words := inavWordN(1, svid, 3, nil)
	words[0] |= 1 << 30 // page bit 1: even-part Page Type = 1 (alert)
	words[4] |= 1 << 30 // page bit 129: odd-part Page Type = 1 (alert)
	frame.StampGalileoINAVCRC(words)

	alertCounter := metrics.DecodeErrorsTotal.WithLabelValues("2", "inav_alert")
	genericCounter := metrics.DecodeErrorsTotal.WithLabelValues("2", "inav")
	alertBefore := testutil.ToFloat64(alertCounter)
	genericBefore := testutil.ToFloat64(genericCounter)

	s.Apply(galileoFrame(svid, words, now))

	if got := testutil.ToFloat64(alertCounter) - alertBefore; got != 1 {
		t.Errorf("inav_alert delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(genericCounter) - genericBefore; got != 0 {
		t.Errorf("generic inav decode-error delta = %v, want 0 (alert is not corruption)", got)
	}
	row, ok := s.FeedSVs(now)["E27@0"]
	if !ok || row.GalileoAlertPage == nil || !*row.GalileoAlertPage || row.HealthCode != 0 || row.GalileoSISStatus != "" {
		t.Errorf("alert page feed row = %+v, want live alert with unknown SIS health", row)
	}
}

// inavWithOSNMA pokes a 40-bit OSNMA pattern into an already-built I/NAV page
// (page bits 146..185, outside the nav-word content) and re-stamps the CRC,
// which protects the field.
func inavWithOSNMA(words []uint32, v uint64) []uint32 {
	page := make([]byte, 32)
	for i := 0; i < 8; i++ {
		page[i*4] = byte(words[i] >> 24)
		page[i*4+1] = byte(words[i] >> 16)
		page[i*4+2] = byte(words[i] >> 8)
		page[i*4+3] = byte(words[i])
	}
	for i := 0; i < 40; i++ {
		p := 146 + i
		if v&(1<<uint(39-i)) != 0 {
			page[p>>3] |= 1 << uint(7-(p&7))
		} else {
			page[p>>3] &^= 1 << uint(7-(p&7))
		}
	}
	for i := 0; i < 8; i++ {
		words[i] = uint32(page[i*4])<<24 | uint32(page[i*4+1])<<16 | uint32(page[i*4+2])<<8 | uint32(page[i*4+3])
	}
	frame.StampGalileoINAVCRC(words)
	return words
}

// TestFeedGalileoOSNMA guards the evidence-exact status: distributing means a
// recent nonzero protocol field, not_distributing means a recent all-zero field,
// and stale means no recent field. None of these claims authentication.
func TestFeedGalileoOSNMA(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod = 19, 55

	// Assembled entry with a live OSNMA field on one of its pages.
	s.Apply(galileoFrame(svid, inavWithOSNMA(inavWordN(1, svid, iod, nil), 0xDEADBEEF01), now))
	s.Apply(galileoFrame(svid, inavWordN(2, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(3, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(4, svid, iod, nil), now))

	sv, ok := s.FeedSVs(now)["E19@0"]
	if !ok {
		t.Fatal("E19@0 missing from svs feed")
	}
	if sv.Osnma == nil || !*sv.Osnma || sv.OsnmaDataStatus != "distributing" {
		t.Fatalf("OSNMA = %v/%q after live field, want true/distributing", sv.Osnma, sv.OsnmaDataStatus)
	}

	// Zero-field pages keep arriving (word 5 here) but nothing live: within the
	// window the flag holds true, past it it decays to false — served false,
	// not absent, because the field IS observed (the SV just isn't in the
	// distributing subset any more).
	later := now.Add(2 * time.Minute)
	s.Apply(galileoFrame(svid, inavWordN(1, svid, iod, nil), later))
	sv = s.FeedSVs(later)["E19@0"]
	if sv.Osnma == nil || *sv.Osnma || sv.OsnmaDataStatus != "not_distributing" {
		t.Fatalf("OSNMA = %v/%q after recent zero field, want false/not_distributing", sv.Osnma, sv.OsnmaDataStatus)
	}
	stale := s.FeedSVs(later.Add(2 * time.Minute))["E19@0"]
	if stale.Osnma == nil || *stale.Osnma || stale.OsnmaDataStatus != "stale" {
		t.Fatalf("OSNMA = %v/%q after reception ages, want false/stale", stale.Osnma, stale.OsnmaDataStatus)
	}

	// An SV that never carried an OSNMA observation serves no flag at all: the
	// F/NAV-only @3 entry (E5a carries no OSNMA — it is an E1-B-only field).
	s2 := New(4)
	for _, pt := range []int{1, 2, 3, 4} {
		s2.Apply(&ingest.RawFrame{
			GnssID: gnss.Galileo, SvID: 14, SigID: 3, Source: "obs-fnav", Recv: now,
			Words: fnavPageWords(14, pt, 7),
		})
	}
	if sv := s2.FeedSVs(now)["E14@3"]; sv.Osnma != nil || sv.OsnmaDataStatus != "" {
		t.Errorf("F/NAV @3 entry serves OSNMA = %v/%q, want absent (E1-B-only field)", sv.Osnma, sv.OsnmaDataStatus)
	}
}

// TestFeedGalileoGGTO guards state/feed half: an I/NAV word 10's
// GST-GPS conversion set must reach the served entry as the raw a0g/a1g/t0g/
// wn0g quartet plus gps_offset_ns evaluated at the feed instant (with a1g=0 the
// evaluation is exactly a0g, independent of the epoch math), and a subsequent
// §5.1.8 all-ones withdrawal must clear all five fields — a stale offset never
// outlives its broadcast withdrawal.
func TestFeedGalileoGGTO(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod = 12, 33

	// A minimal served entry needs an assembled ephemeris (FeedSVs skips
	// eph-less SVs); GGTO itself rides word 10, outside that set.
	s.Apply(galileoFrame(svid, inavWordN(1, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(2, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(3, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(4, svid, iod, nil), now))

	word10 := func(mutate func(c []byte)) []uint32 {
		content := make([]byte, 16)
		inavSetBits(content, 0, 10, 6)
		if mutate != nil {
			mutate(content)
		}
		return inavContentWords(content)
	}
	s.Apply(galileoFrame(svid, word10(func(c []byte) {
		inavSetBits(c, 86, 0xFFEC, 16) // A0G raw = −20 → −20×2⁻³⁵ s ≈ −0.58 ns
		inavSetBits(c, 114, 10, 8)     // t0G = 36000 s
		inavSetBits(c, 122, 5, 6)      // WN0G = 5 (truncated)
	}), now))

	sv, ok := s.FeedSVs(now)["E12@0"]
	if !ok {
		t.Fatal("E12@0 missing from svs feed")
	}
	wantA0 := -20.0 / float64(uint64(1)<<35)
	if sv.A0G == nil || *sv.A0G != wantA0 {
		t.Fatalf("a0g = %v, want %v", sv.A0G, wantA0)
	}
	if sv.A1G == nil || *sv.A1G != 0 {
		t.Errorf("a1g = %v, want 0", sv.A1G)
	}
	if sv.T0G == nil || *sv.T0G != 36000 {
		t.Errorf("t0g = %v, want 36000", sv.T0G)
	}
	if sv.WN0G == nil || *sv.WN0G != 5 {
		t.Errorf("wn0g = %v, want 5", sv.WN0G)
	}
	// a1g = 0 ⇒ the evaluated offset is exactly a0g, whatever the epoch.
	if sv.GpsOffsetNs == nil || *sv.GpsOffsetNs != wantA0*1e9 {
		t.Errorf("gps_offset_ns = %v, want %v", sv.GpsOffsetNs, wantA0*1e9)
	}

	// The all-ones withdrawal clears the whole surface.
	s.Apply(galileoFrame(svid, word10(func(c []byte) {
		inavSetBits(c, 86, 0xFFFF, 16)
		inavSetBits(c, 102, 0xFFF, 12)
		inavSetBits(c, 114, 0xFF, 8)
		inavSetBits(c, 122, 0x3F, 6)
	}), now))
	sv = s.FeedSVs(now)["E12@0"]
	if sv.GpsOffsetNs != nil || sv.A0G != nil || sv.A1G != nil || sv.T0G != nil || sv.WN0G != nil {
		t.Errorf("withdrawn GGTO still served: off=%v a0g=%v a1g=%v t0g=%v wn0g=%v",
			sv.GpsOffsetNs, sv.A0G, sv.A1G, sv.T0G, sv.WN0G)
	}
}

// TestFeedGalileoGGTOOffsetEpoch guards regression fix(c): TestFeedGalileoGGTO above
// deliberately broadcasts a1g=0, which makes gps_offset_ns exactly a0g and
// leaves the whole Eq. 24 epoch machinery unpinned — verification showed that
// flipping dt's sign in feed.go, and even deleting the DisambiguateWeek call
// outright, passed both suites. This case broadcasts a NONZERO a1g so the
// A1G·dt rate term dominates the served offset, and derives the expected dt
// from gnsstime.TOWAt — which knows nothing of DisambiguateWeek — so the
// expectation is independent of the machinery it pins.
//
// The fixture: WN0G is broadcast as the low 6 bits of the CURRENT GST week, so
// §5.1.8's ±31-week bound resolves the truncated field (mod 64) back to that
// same week and the reference epoch lands inside the current week, making
// dt = TOW_now − t0G exactly. Serve the truncated 6-bit value as if it were a
// full week number instead and the reference jumps ~1216 weeks into the past
// (dt ≈ 735 Ms, offset ≈ 653 µs instead of ≈ 192 ns); flip dt's sign and the
// rate term inverts. Either regression misses this expectation by orders of
// magnitude.
func TestFeedGalileoGGTOOffsetEpoch(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod = 13, 44
	const leap = 18 // matches gpsUTCOffset's compiled-in default

	gstWeek, ok := gnsstime.WeekAt(gnsstime.SysGalileo, float64(now.Unix()), leap)
	if !ok {
		t.Fatal("WeekAt(SysGalileo) failed")
	}
	tow, ok := gnsstime.TOWAt(gnsstime.SysGalileo, float64(now.Unix()), leap)
	if !ok {
		t.Fatal("TOWAt(SysGalileo) failed")
	}
	const t0gRaw = 10 // × 3600 s = 36000 s, comfortably inside the week
	const t0g = t0gRaw * 3600.0
	if tow <= t0g {
		t.Fatalf("fixture assumes t0G (%v) precedes the wall-clock TOW (%v) so dt > 0", t0g, tow)
	}
	wn0g := gstWeek % 64 // the 6-bit truncation the SV actually broadcasts

	s.Apply(galileoFrame(svid, inavWordN(1, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(2, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(3, svid, iod, nil), now))
	s.Apply(galileoFrame(svid, inavWordN(4, svid, iod, nil), now))

	// A0G ≈ −0.58 ns; A1G positive and well inside its 12-bit signed range.
	a0gRaw, a1gRaw := int64(-20), int64(2000)
	content := make([]byte, 16)
	inavSetBits(content, 0, 10, 6)
	inavSetBits(content, 86, uint64(a0gRaw)&0xFFFF, 16)
	inavSetBits(content, 102, uint64(a1gRaw), 12)
	inavSetBits(content, 114, t0gRaw, 8)
	inavSetBits(content, 122, uint64(wn0g), 6)
	s.Apply(galileoFrame(svid, inavContentWords(content), now))

	sv, ok := s.FeedSVs(now)["E13@0"]
	if !ok {
		t.Fatal("E13@0 missing from svs feed")
	}
	a0 := float64(a0gRaw) / float64(uint64(1)<<35)
	a1 := float64(a1gRaw) / float64(uint64(1)<<51)
	if sv.A1G == nil || *sv.A1G != a1 {
		t.Fatalf("a1g = %v, want %v", sv.A1G, a1)
	}
	dt := tow - t0g // the reference week IS the current week — see the fixture note above
	want := (a0 + a1*dt) * 1e9
	if sv.GpsOffsetNs == nil {
		t.Fatal("gps_offset_ns not served")
	}
	if diff := *sv.GpsOffsetNs - want; diff > 1e-6 || diff < -1e-6 {
		t.Errorf("gps_offset_ns = %v ns, want %v ns (Eq. 24 with dt = TOW_now − t0G = %v s)",
			*sv.GpsOffsetNs, want, dt)
	}
	// Belt and braces: the rate term must actually dominate, or this test would
	// still pass with the A1G·dt term dropped entirely.
	if rate := a1 * dt * 1e9; rate < 100 || rate < -a0*1e9*10 {
		t.Fatalf("fixture no longer exercises the rate term: a1·dt = %v ns vs a0 = %v ns", rate, a0*1e9)
	}
}

// TestApplyGalileoINAVTGDRefresh guards regression fix (I/NAV half): BGD sits OUTSIDE
// the IODnav-covered data set (GAL-OS-SIS-ICD-2.2 §5.1.9.2/Table 78), so a
// mid-data-set BGD revision arrives on a repeat of word 5 with no IODnav change
// — and the same-IODnav early return in applyGalileoINAV means the assembly
// path will never see it. The freshest-wins fold in the word-5 arm is the only
// thing that carries it into the served clock; deleting that fold failed
// nothing before this test existed.
func TestApplyGalileoINAVTGDRefresh(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod = 15, 51
	const bgdScale = 1.0 / float64(uint64(1)<<32)

	// BGD(E1,E5b) at bit 57 (Table 46) is the I/NAV clock's group-delay pair
	// — BGD(E1,E5a) at bit 47 belongs to the F/NAV clock and must not
	// move this TGD.
	word5 := func(bgdE1E5bRaw uint64) []uint32 {
		return inavWordN(5, 0, 0, func(c []byte) { inavSetBits(c, 57, bgdE1E5bRaw&0x3FF, 10) })
	}

	// Word 5 arrives FIRST so the INITIAL TGD comes through the word-1..4
	// assembly (which passes galW[5] to AssembleGalileo). Anything the second
	// word 5 changes below is therefore attributable to the fold alone.
	s.Apply(galileoFrame(svid, word5(41), now))
	for _, wt := range []int{1, 2, 3, 4} {
		s.Apply(galileoFrame(svid, inavWordN(wt, svid, iod, nil), now))
	}

	key := Key{G: gnss.Galileo, Sv: svid, Sig: 0}
	st := s.shardFor(key).m[key]
	if st == nil || !st.haveEph {
		t.Fatalf("I/NAV ephemeris not assembled: %+v", st)
	}
	if want := 41 * bgdScale; st.clk.TGD != want {
		t.Fatalf("initial TGD = %v, want %v", st.clk.TGD, want)
	}

	// Same data set (IODnav unchanged), revised BGD — negative, so a sign
	// regression in the refresh path cannot pass either.
	s.Apply(galileoFrame(svid, word5(1013), now)) // 10-bit two's complement −11
	if want := -11 * bgdScale; st.clk.TGD != want {
		t.Errorf("TGD after BGD revision = %v, want %v — the word-5 freshest-wins fold did not refresh the served clock", st.clk.TGD, want)
	}
	if st.iod != iod {
		t.Errorf("IODnav = %d, want %d (a BGD revision must not be mistaken for a new data set)", st.iod, iod)
	}
}

// TestFeedGalileoSISANAPAServesAccIndex guards regression fix (the Galileo sibling of
// URA-15 rule): an SV broadcasting SISA index 255 — "No Accuracy
// Prediction Available (NAPA) … an indicator of a potential anomalous SIS"
// (GAL-OS-SIS-ICD-2.2 §5.1.12 Table 91) — must not serve as a healthy entry
// with the accuracy silently absent, indistinguishable from "word 3 not decoded
// yet". The feed serves sisa_valid=false with no sisa_m (there is no metres
// value) but exposes acc_index=255, which is what routes the SV into the
// detector's no_accuracy classification so the transition into NAPA fires a
// sisa_change event.
func TestFeedGalileoSISANAPAServesAccIndex(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod = 11, 42

	apply := func(sisa int) {
		s.Apply(galileoFrame(svid, inavWordN(1, svid, iod, nil), now))
		s.Apply(galileoFrame(svid, inavWordN(2, svid, iod, nil), now))
		s.Apply(galileoFrame(svid, inavWordN(3, svid, iod, func(c []byte) {
			inavSetBits(c, 120, uint64(sisa), 8) // SISA(E1,E5b) @120, Table 44
		}), now))
		s.Apply(galileoFrame(svid, inavWordN(4, svid, iod, nil), now))
	}

	apply(255)
	sv, ok := s.FeedSVs(now)["E11@0"]
	if !ok {
		t.Fatal("E11@0 missing from svs feed")
	}
	if sv.SISAValid || sv.SISAM != nil {
		t.Errorf("NAPA served as a real accuracy: sisa_valid=%v sisa_m=%v", sv.SISAValid, sv.SISAM)
	}
	if sv.AccIndex == nil || *sv.AccIndex != 255 {
		t.Fatalf("acc_index = %v, want 255 (the NAPA sentinel itself must be served)", sv.AccIndex)
	}

	// A nominal index (same SV, new IODnav so the set re-assembles) serves both
	// the metres value and the raw index: 107 → 2 m + 7×16 cm = 3.12 m (Table 91
	// band 100–125).
	s2 := New(4)
	s2.Apply(galileoFrame(svid, inavWordN(1, svid, iod, nil), now))
	s2.Apply(galileoFrame(svid, inavWordN(2, svid, iod, nil), now))
	s2.Apply(galileoFrame(svid, inavWordN(3, svid, iod, func(c []byte) {
		inavSetBits(c, 120, 107, 8)
	}), now))
	s2.Apply(galileoFrame(svid, inavWordN(4, svid, iod, nil), now))
	sv = s2.FeedSVs(now)["E11@0"]
	if !sv.SISAValid || sv.SISAM == nil {
		t.Fatalf("SISA 107: sisa_valid=%v sisa_m=%v, want a decoded metres value", sv.SISAValid, sv.SISAM)
	}
	if got := *sv.SISAM; got < 3.119 || got > 3.121 {
		t.Errorf("sisa_m = %v, want 3.12 (index 107, Table 91)", got)
	}
	if sv.AccIndex == nil || *sv.AccIndex != 107 {
		t.Errorf("acc_index = %v, want 107", sv.AccIndex)
	}
}
