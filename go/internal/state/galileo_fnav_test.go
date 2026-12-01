package state

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/clock"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// fnavPageWords builds one raw 8-word (256-bit) Galileo E5a F/NAV page with the given page type
// and IODnav, at the bit offsets DecodeGalileoFNAV reads (page type @0, 6 bits; IODnav @12 for
// page 1 — after its SVID field — else @6). Every other field is left zero: this exercises the
// state-level dispatch → accumulate → assemble wiring, not orbit numerics (the field offsets and
// IODnav-match rules are covered by gnss/frame's F/NAV unit tests).
func fnavPageWords(svid, pageType, iod int) []uint32 {
	buf := make([]byte, 32)
	setBits := func(off int, v uint64, n int) {
		for i := 0; i < n; i++ {
			if v&(1<<uint(n-1-i)) != 0 {
				p := off + i
				buf[p>>3] |= 1 << uint(7-(p&7))
			}
		}
	}
	setBits(0, uint64(pageType), 6)
	if pageType == 1 {
		setBits(6, uint64(svid), 6) // page 1 names its transmitter (Table 30)
		setBits(12, uint64(iod), 10)
	} else {
		setBits(6, uint64(iod), 10)
	}
	words := make([]uint32, 8)
	for i := 0; i < 8; i++ {
		words[i] = uint32(buf[i*4])<<24 | uint32(buf[i*4+1])<<16 | uint32(buf[i*4+2])<<8 | uint32(buf[i*4+3])
	}
	frame.StampGalileoFNAVCRC(words)
	return words
}

// fnavPage1WithBGD builds an F/NAV page 1 carrying a raw BGD(E1,E5a) value at
// bit 143 (GAL-OS-SIS-ICD-2.2 Table 30, 10-bit two's complement × 2⁻³²)
// alongside the page type and IODnav — everything else zero, as in
// fnavPageWords.
func fnavPage1WithBGD(svid, iod int, bgdRaw uint64) []uint32 {
	buf := make([]byte, 32)
	setBits := func(off int, v uint64, n int) {
		for i := 0; i < n; i++ {
			if v&(1<<uint(n-1-i)) != 0 {
				p := off + i
				buf[p>>3] |= 1 << uint(7-(p&7))
			}
		}
	}
	setBits(0, 1, 6)            // page type 1
	setBits(6, uint64(svid), 6) // SVID (Table 30)
	setBits(12, uint64(iod), 10)
	setBits(143, bgdRaw&0x3FF, 10)
	words := make([]uint32, 8)
	for i := 0; i < 8; i++ {
		words[i] = uint32(buf[i*4])<<24 | uint32(buf[i*4+1])<<16 | uint32(buf[i*4+2])<<8 | uint32(buf[i*4+3])
	}
	frame.StampGalileoFNAVCRC(words)
	return words
}

func hasCap(caps []StationCapability, g, sig int) bool {
	for _, c := range caps {
		if c.Gnss == g && c.Sig == sig {
			return true
		}
	}
	return false
}

// TestApplyGalileoFNAVPage1SVIDMismatchDropped: F/NAV page 1 carries the
// transmitting SVID inside the CRC-24Q boundary (GAL-OS-SIS-ICD-2.2 Table 30).
// A CRC-valid page 1 from SV 7 tagged svId 14 must be dropped before buffering
// and before the capability fingerprint (counted under prn_mismatch), so SV 7's
// clock, SISA and health never reach E14@3; the genuine page 1 then assembles.
func TestApplyGalileoFNAVPage1SVIDMismatchDropped(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod, source = 14, 7, "obs-mislabeled"
	counter := metrics.DecodeErrorsTotal.WithLabelValues("2", "prn_mismatch")
	decoded := metrics.DecodeTotal.WithLabelValues("2", "fnav")
	apply := func(src string, words []uint32) {
		s.Apply(&ingest.RawFrame{GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: src, Recv: now, Words: words})
	}
	for _, pt := range []int{2, 3, 4} {
		apply("obs-fnav", fnavPageWords(svid, pt, iod))
	}
	before, decodedBefore := testutil.ToFloat64(counter), testutil.ToFloat64(decoded)
	apply(source, fnavPageWords(7, 1, iod)) // SV 7's page 1 under svId 14
	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Fatalf("prn_mismatch delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(decoded) - decodedBefore; got != 0 {
		t.Errorf("fnav DecodeTotal delta = %v, want 0 (a mis-attributed page is not a decode)", got)
	}
	if caps := s.FeedStationCapabilities(now)[source]; len(caps) != 0 {
		t.Errorf("mis-attributed page 1 recorded capability %+v, want none", caps)
	}
	key := Key{G: gnss.Galileo, Sv: svid, Sig: 3}
	if st := s.shardFor(key).m[key]; st == nil || st.fnav[1] != nil || st.haveEph || st.haveHealth {
		t.Fatalf("foreign page 1 was buffered, assembled or folded: %+v", st)
	}

	apply("obs-fnav", fnavPageWords(svid, 1, iod))
	if st := s.shardFor(key).m[key]; st == nil || !st.haveEph || st.iod != iod {
		t.Fatalf("genuine page 1 did not complete the E14@3 set: %+v", st)
	}
}

// TestApplyGalileoFNAVAssemblesE5aEntry verifies F/NAV wiring: E5a F/NAV pages (u-blox
// sigId 3, E5a-I) are dispatched to applyGalileoFNAV, accumulated across the 4-page cadence,
// assembled into a SEPARATE E##@3 SV-state entry (not overwriting the E1-B I/NAV Sig:0 set),
// and recorded as an observed (Galileo, 3) capability.
func TestApplyGalileoFNAVAssemblesE5aEntry(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod, source = 14, 7, "obs-fnav"

	for _, pt := range []int{1, 2, 3, 4} {
		s.Apply(&ingest.RawFrame{
			GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: source, Recv: now,
			Words: fnavPageWords(svid, pt, iod),
		})
	}

	key := Key{G: gnss.Galileo, Sv: svid, Sig: 3}
	st := s.shardFor(key).m[key]
	if st == nil || !st.haveEph {
		t.Fatalf("E5a F/NAV ephemeris not assembled: %+v", st)
	}
	if st.iod != iod {
		t.Errorf("assembled IODnav = %d, want %d", st.iod, iod)
	}

	// The E1-B I/NAV entry (Sig:0) must be untouched — F/NAV is its own signal, keyed on sig 3.
	inavKey := Key{G: gnss.Galileo, Sv: svid, Sig: 0}
	if inav := s.shardFor(inavKey).m[inavKey]; inav != nil {
		t.Errorf("F/NAV must not create/modify the I/NAV Sig:0 entry, got %+v", inav)
	}

	if caps := s.FeedStationCapabilities(now)[source]; !hasCap(caps, int(gnss.Galileo), 3) {
		t.Errorf("observed capability (Galileo,3) not recorded: %+v", caps)
	}
}

// TestApplyGalileoFNAVR119RejectsBadPageType guards regression fix completeness half: an E5a
// frame whose page type is outside the F/NAV nominal set (here 7) is a decode error — it must
// NOT create SV state and must NOT install the durable capability fingerprint (a corrupt or
// mis-tagged frame otherwise permanently arms the capability-loss/impossible detectors).
func TestApplyGalileoFNAVR119RejectsBadPageType(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, source = 21, "obs-junk"

	s.Apply(&ingest.RawFrame{
		GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: source, Recv: now,
		Words: fnavPageWords(svid, 7, 0), // page type 7: outside the nominal F/NAV set (1..6)
	})

	key := Key{G: gnss.Galileo, Sv: svid, Sig: 3}
	if st := s.shardFor(key).m[key]; st != nil {
		t.Errorf("a bad-page-type F/NAV frame must not create SV state, got %+v", st)
	}
	if caps := s.FeedStationCapabilities(now)[source]; hasCap(caps, int(gnss.Galileo), 3) {
		t.Errorf("a bad-page-type frame must not install durable (Galileo,3) capability: %+v", caps)
	}
}

// TestApplyGalileoFNAVTGDRefresh guards regression fix (F/NAV half, the regression fix fold):
// BGD(E1,E5a) rides page 1 but sits OUTSIDE the IODnav-covered data set
// (GAL-OS-SIS-ICD-2.2 §5.1.9.2/Table 78), so a mid-data-set revision arrives on
// a page-1 repeat with an unchanged IODnav — which the assembly path below the
// fold early-returns on. Only the freshest-wins fold in the page-1 arm carries
// it into the served @3 clock, and deleting that fold failed nothing before
// this test. The expected value is the ALREADY-SCALED Eq. 19 group delay
// ((f_E1/f_E5a)²·BGD), because the F/NAV entry's tracked signal E5a is the f2
// of the (E1,E5a) clock pair — a fold that forwarded the raw BGD instead would
// also fail here.
func TestApplyGalileoFNAVTGDRefresh(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, iod, source = 19, 23, "obs-fnav-bgd"
	const bgdScale = 1.0 / float64(uint64(1)<<32)

	apply := func(words []uint32) {
		s.Apply(&ingest.RawFrame{
			GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: source, Recv: now, Words: words,
		})
	}

	// Pages 2–4 first, then page 1: the INITIAL TGD therefore arrives through
	// the assembly (the page-1 fold is a no-op while haveClk is still false),
	// so whatever the second page 1 changes is attributable to the fold alone.
	for _, pt := range []int{2, 3, 4} {
		apply(fnavPageWords(svid, pt, iod))
	}
	apply(fnavPage1WithBGD(svid, iod, 41))

	key := Key{G: gnss.Galileo, Sv: svid, Sig: 3}
	st := s.shardFor(key).m[key]
	if st == nil || !st.haveEph {
		t.Fatalf("E5a F/NAV ephemeris not assembled: %+v", st)
	}
	if want := 41 * bgdScale * clock.E5aGroupDelayFactor; st.clk.TGD != want {
		t.Fatalf("initial TGD = %v, want %v", st.clk.TGD, want)
	}

	// Same data set (IODnav unchanged), revised BGD — negative, so a sign
	// regression in the refresh path cannot pass either.
	apply(fnavPage1WithBGD(svid, iod, 1013)) // 10-bit two's complement −11
	if want := -11 * bgdScale * clock.E5aGroupDelayFactor; st.clk.TGD != want {
		t.Errorf("TGD after BGD revision = %v, want %v — the page-1 freshest-wins fold did not refresh the served @3 clock", st.clk.TGD, want)
	}
	if st.iod != iod {
		t.Errorf("IODnav = %d, want %d (a BGD revision must not be mistaken for a new data set)", st.iod, iod)
	}
}

func TestApplyGalileoFNAVDummyPageIsNotError(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, source = 22, "obs-dummy"
	errCounter := metrics.DecodeErrorsTotal.WithLabelValues("2", "fnav")
	before := testutil.ToFloat64(errCounter)
	s.Apply(&ingest.RawFrame{
		GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: source, Recv: now,
		Words: fnavPageWords(svid, 63, 0),
	})
	if got := testutil.ToFloat64(errCounter) - before; got != 0 {
		t.Errorf("dummy page decode-error delta = %v, want 0", got)
	}
	row, ok := s.FeedSVs(now)["E22@3"]
	if !ok || row.GalileoDummy == nil || !*row.GalileoDummy || row.GalileoSISStatus != GalileoSISUnhealthy || row.HealthCode != 3 {
		t.Errorf("dummy page feed row = %+v, want explicit unhealthy dummy status", row)
	}
}

// TestApplyGalileoFNAVBadCRCNoStateNoCapability pins the regression fix state-level
// contract the frame-package tests cannot see: a CRC-failing sigId-3 page must
// be rejected BEFORE any mutation — no @3 SV entry, no (Galileo,3) capability
// evidence — and counted on the CRC metric, not the decode-error one. The
// return-before-mutation ordering in applyGalileoFNAV is structurally correct
// today; this test keeps a future reordering (capability recorded above the
// error return, the exact regression fix regression class) from shipping silently.
func TestApplyGalileoFNAVBadCRCNoStateNoCapability(t *testing.T) {
	s := New(4)
	now := time.Unix(1_700_000_000, 0)
	const svid, source = 23, "obs-badcrc"
	words := fnavPageWords(svid, 1, 64)
	words[0] ^= 1 << 20 // flip a data bit AFTER the CRC stamp: structurally corrupt
	crcCounter := metrics.NavCRCFailTotal.WithLabelValues("2", "3", source)
	errCounter := metrics.DecodeErrorsTotal.WithLabelValues("2", "fnav")
	crcBefore, errBefore := testutil.ToFloat64(crcCounter), testutil.ToFloat64(errCounter)
	s.Apply(&ingest.RawFrame{
		GnssID: gnss.Galileo, SvID: svid, SigID: 3, Source: source, Recv: now,
		Words: words,
	})
	if got := testutil.ToFloat64(crcCounter) - crcBefore; got != 1 {
		t.Errorf("nav_crc_fail_total delta = %v, want 1 (CRC rejection routes to the CRC metric)", got)
	}
	if got := testutil.ToFloat64(errCounter) - errBefore; got != 0 {
		t.Errorf("decode-error delta = %v, want 0 (a CRC failure is not a structural decode error)", got)
	}
	key := Key{G: gnss.Galileo, Sv: svid, Sig: 3}
	if st := s.shardFor(key).m[key]; st != nil {
		t.Errorf("CRC-failing page created SV state: %+v", st)
	}
	if caps := s.FeedStationCapabilities(now)[source]; hasCap(caps, int(gnss.Galileo), 3) {
		t.Error("CRC-failing page installed (Galileo,3) capability evidence")
	}
}
