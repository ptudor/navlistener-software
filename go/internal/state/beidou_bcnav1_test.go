package state

import (
	"encoding/binary"
	"math"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// C30's B-CNAV1 frames as a ZED-X20P delivered them at bcnav1TestTime: the
// subframe 1 and 2 of one frame, and subframe 3 pages of the frames after it
// (gnss/frame/beidou_bcnav1_test.go holds the same words and their values).
var (
	bcnav1TestTime = time.Unix(1796967825, 0).UTC() // 2026-12-11 05:43:45 UTC, BDT week 1092

	bcnav1TestSubframe1 = []uint32{0x7b574493, 0x95eff5d3, 0x1f000000}
	bcnav1TestSubframe2 = []uint32{
		0x2223e81a, 0x1b773009, 0x80540092, 0xd456d9ff, 0xe0e246b4, 0xf13c0045, 0x272f8d3e,
		0x9a3f26ed, 0x2867c4cd, 0xc312fed7, 0x5804ec00, 0x68003002, 0x1eb40323, 0xcc03f380,
		0x1c1bbb89, 0x86345007, 0x8cc007a6, 0xff87c600, 0x2ae55243,
	}
	bcnav1TestPage1 = []uint32{
		0x04020bc9, 0xefc9be43, 0x9263a02f, 0xd0d05000, 0x10020004, 0x6d472220, 0x8f702000,
		0x0000cc7d, 0xd34ff10e,
	}
	bcnav1TestPage2 = []uint32{
		0x0803793d, 0xf9110b9d, 0xc0273d00, 0x7b009d34, 0x01fc0271, 0xd008300f, 0x50000000,
		0x0000dbaa, 0xb16a266d,
	}
	bcnav1TestPage3 = []uint32{
		0x0c020697, 0x80c0fff7, 0x592ba4f8, 0x4eaffcc7, 0xc2ff0b00, 0x9111b51f, 0xfbd7fea7,
		0x0000c079, 0x3fff80e5,
	}
	bcnav1TestPage4 = []uint32{
		0x1003793d, 0xfaf9110b, 0x80b004a5, 0x14a4217e, 0xd21c10dd, 0x6c11ff80, 0x00000000,
		0x0000993f, 0x34053071,
	}
	bcnav1TestPage60 = []uint32{
		0xf002c269, 0xacb46c79, 0xda2893ee, 0xde2e79d8, 0x34859c79, 0x8b0bea95, 0x5eaa9d7c,
		0x79bcb16b, 0xb1783f87,
	}
)

// bcnav1TestField names a field of a subframe 2 or 3 to overwrite.
type bcnav1TestField struct {
	start, bits int
	value       uint64
}

// bcnav1TestPatch returns a subframe 2 or 3 with fields overwritten and its
// CRC-24Q made to match again.
func bcnav1TestPatch(words []uint32, fields ...bcnav1TestField) []uint32 {
	message := 264
	if len(words) == 19 {
		message = 600
	}
	buf := make([]byte, len(words)*4)
	for i, w := range words {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	put := func(f bcnav1TestField) {
		for i := 0; i < f.bits; i++ {
			bit, mask := f.start+i, byte(1)<<(7-(f.start+i)%8)
			buf[bit/8] &^= mask
			if f.value>>(f.bits-1-i)&1 != 0 {
				buf[bit/8] |= mask
			}
		}
	}
	for _, f := range fields {
		put(f)
	}
	put(bcnav1TestField{message - 24, 24, uint64(frame.CRC24QBits(buf, 0, message-24))})
	out := make([]uint32, len(words))
	for i := range out {
		out[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return out
}

func bcnav1TestFrame(source string, sv int, at time.Time, words []uint32) *ingest.RawFrame {
	return &ingest.RawFrame{Source: source, GnssID: gnss.BeiDou, SvID: sv, SigID: bcnav1Signal, Recv: at, Words: words}
}

func TestBCNAV1RowFromCapturedFrames(t *testing.T) {
	s := New(4)
	at := bcnav1TestTime
	decoded := metrics.DecodeTotal.WithLabelValues("3", "bcnav1")
	before := testutil.ToFloat64(decoded)
	for i, words := range [][]uint32{bcnav1TestSubframe1, bcnav1TestSubframe2, bcnav1TestPage1, bcnav1TestPage2, bcnav1TestPage3, bcnav1TestPage4, bcnav1TestPage60} {
		s.Apply(bcnav1TestFrame("x20", 30, at.Add(time.Duration(i)*time.Second), words))
	}
	now := at.Add(10 * time.Second)
	s.Propagate(now)
	if got := testutil.ToFloat64(decoded) - before; got != 7 {
		t.Errorf("decoded frames counted = %v, want 7", got)
	}

	sv, ok := s.FeedSVs(now)["C30@6"]
	if !ok {
		t.Fatalf("no C30@6 row; rows: %v", s.FeedSVs(now))
	}
	if sv.GnssID != 3 || sv.SvID != 30 || sv.SigID != 6 || sv.HealthCode != 1 {
		t.Errorf("row = %d:%d@%d health %d", sv.GnssID, sv.SvID, sv.SigID, sv.HealthCode)
	}
	if sv.IOD == nil || *sv.IOD != 13 {
		t.Errorf("iod = %v, want 13", sv.IOD)
	}
	if sv.Af0 == nil || *sv.Af0 != 0.000581313215661794 || sv.Af1 == nil || *sv.Af1 != 6.866507362701668e-12 {
		t.Errorf("clock = %v %v", sv.Af0, sv.Af1)
	}
	if sv.Dif == nil || *sv.Dif || sv.Sif == nil || *sv.Sif || sv.Aif == nil || *sv.Aif || sv.Sismai == nil || *sv.Sismai != 1 {
		t.Errorf("flags = %v %v %v sismai %v", sv.Dif, sv.Sif, sv.Aif, sv.Sismai)
	}
	// SISAIoe 0, SISAIocb 30, SISAIoc1 7, SISAIoc2 7, packed and never converted.
	if sv.AccIndex == nil || *sv.AccIndex != 30<<6|7<<3|7 || sv.SISAValid {
		t.Errorf("accuracy index = %v, metres valid %v", sv.AccIndex, sv.SISAValid)
	}
	if sv.Bdgim == nil || *sv.Bdgim != [9]float64{19.375, -3.5, 7.125, 4.75, -7.25, 0.25, -0.375, 1.625, 0.625} {
		t.Errorf("bdgim = %v", sv.Bdgim)
	}
	if sv.DtLS == nil || *sv.DtLS != 4 || sv.WnLSF == nil || *sv.WnLSF != 573 {
		t.Errorf("BDT-UTC leap fields = %v %v", sv.DtLS, sv.WnLSF)
	}
	if sv.WnMismatch == nil || *sv.WnMismatch {
		t.Errorf("week 1092 at %v reported as a mismatch: %v", at, sv.WnMismatch)
	}
	if sv.XM == nil || sv.YM == nil || sv.ZM == nil {
		t.Fatal("no position from the subframe 2 ephemeris")
	}
	// A MEO satellite: semi-major axis 27 906 km, nearly circular.
	if r := math.Sqrt(*sv.XM**sv.XM + *sv.YM**sv.YM + *sv.ZM**sv.ZM); r < 27.8e6 || r > 28.0e6 {
		t.Errorf("orbit radius = %.0f m", r)
	}
	if sv.Conf != 1 {
		t.Errorf("conf = %d, want the one station", sv.Conf)
	}

	// The signal is B1C as a whole (3:5), demonstrated by every frame.
	var found bool
	for _, c := range s.FeedStationCapabilities(now)["x20"] {
		if c.Gnss == 3 && c.Sig == 5 {
			found = c.Count == 7
		}
	}
	if !found {
		t.Errorf("capabilities = %+v, want 3:5 with 7 frames", s.FeedStationCapabilities(now)["x20"])
	}

	// Page 4 described C23: its midi almanac is kept under the message that carried it.
	var record *AlmanacRecord
	for _, r := range s.FeedAlmanacRecords(now) {
		if r.Source == almanacSourceBeiDouBCNAV1 {
			r := r
			record = &r
		}
	}
	if record == nil || record.Name != "C23" || record.Transmitter != "C30" || record.BeiDouBCNAV1 == nil || record.BeiDouBCNAV2 != nil ||
		record.BeiDouBCNAV1.PRN != 23 || record.BeiDouBCNAV1.Week != 1092 || record.BeiDouBCNAV1.TimeOfApplicabilityS != 188416 {
		t.Errorf("almanac record = %+v", record)
	}
}

// Subframe 1 is the one subframe that names its satellite. One that names
// another gives no row, no reception and no capability.
func TestBCNAV1SubframeOneMustNameItsSatellite(t *testing.T) {
	s := New(4)
	mismatch := metrics.DecodeErrorsTotal.WithLabelValues("3", "prn_mismatch")
	before := testutil.ToFloat64(mismatch)
	s.Apply(bcnav1TestFrame("x20", 31, bcnav1TestTime, bcnav1TestSubframe1))
	if got := testutil.ToFloat64(mismatch) - before; got != 1 {
		t.Errorf("prn_mismatch counted = %v, want 1", got)
	}
	if rows := s.FeedSVs(bcnav1TestTime); len(rows) != 0 {
		t.Errorf("a mis-attributed subframe made rows: %v", rows)
	}
	if caps := s.FeedStationCapabilities(bcnav1TestTime)["x20"]; len(caps) != 0 {
		t.Errorf("a mis-attributed subframe demonstrated a capability: %+v", caps)
	}

	// Named correctly it demonstrates the signal. The row is served once a
	// subframe 2 has given it an orbit, with no health until a page gives one.
	s.Apply(bcnav1TestFrame("x20", 30, bcnav1TestTime, bcnav1TestSubframe1))
	if caps := s.FeedStationCapabilities(bcnav1TestTime)["x20"]; len(caps) != 1 || caps[0].Gnss != 3 || caps[0].Sig != 5 {
		t.Errorf("capabilities after subframe 1 = %+v, want 3:5", caps)
	}
	if _, ok := s.FeedSVs(bcnav1TestTime)["C30@6"]; ok {
		t.Error("a row was served before any ephemeris")
	}
	s.Apply(bcnav1TestFrame("x20", 30, bcnav1TestTime, bcnav1TestSubframe2))
	sv, ok := s.FeedSVs(bcnav1TestTime)["C30@6"]
	if !ok || sv.HealthCode != 0 || sv.IOD == nil || sv.Dif != nil {
		t.Errorf("row after subframes 1 and 2 = %+v, present %v", sv, ok)
	}
}

func TestBCNAV1HealthAndFlagsFollowTheNewestPage(t *testing.T) {
	s := New(4)
	at := bcnav1TestTime
	row := func() FeedSV { return s.FeedSVs(at)["C30@6"] }

	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestSubframe2))
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPage2))
	if sv := row(); sv.HealthCode != 1 || sv.Dif == nil || *sv.Dif {
		t.Fatalf("healthy page: health %d, dif %v", sv.HealthCode, sv.Dif)
	}
	// HS 1 "unhealthy or in the test" with DIF and AIF raised and SISMAI 9, on a page 3.
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPatch(bcnav1TestPage3,
		bcnav1TestField{6, 2, 1}, bcnav1TestField{8, 1, 1}, bcnav1TestField{10, 1, 1}, bcnav1TestField{11, 4, 9})))
	sv := row()
	if sv.HealthCode != 3 || sv.Dif == nil || !*sv.Dif || *sv.Sif || !*sv.Aif || *sv.Sismai != 9 {
		t.Fatalf("raised page: health %d, flags %v %v %v, sismai %v", sv.HealthCode, *sv.Dif, *sv.Sif, *sv.Aif, *sv.Sismai)
	}
	// A page type the ICD does not define changes neither.
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPage60))
	if sv := row(); sv.HealthCode != 3 || !*sv.Dif || *sv.Sismai != 9 {
		t.Errorf("an undefined page changed the row: health %d, dif %v, sismai %v", sv.HealthCode, *sv.Dif, *sv.Sismai)
	}
	// The next defined page clears them.
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPage4))
	if sv := row(); sv.HealthCode != 1 || *sv.Dif || *sv.Aif || *sv.Sismai != 1 {
		t.Errorf("cleared page: health %d, flags %v %v, sismai %v", sv.HealthCode, *sv.Dif, *sv.Aif, *sv.Sismai)
	}
	// A reserved health value is not-ok, never healthy.
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPatch(bcnav1TestPage2, bcnav1TestField{6, 2, 2})))
	if sv := row(); sv.HealthCode != 2 {
		t.Errorf("reserved HS 2: health %d, want 2", sv.HealthCode)
	}
}

// SISAIoe is on pages 1 and 3 and the SISAIoc block on pages 1, 2 and 4. A
// page that lacks one part must not zero it.
func TestBCNAV1AccuracyIndexKeepsThePartAPageLacks(t *testing.T) {
	s := New(4)
	at := bcnav1TestTime
	index := func() int {
		t.Helper()
		sv := s.FeedSVs(at)["C30@6"]
		if sv.AccIndex == nil {
			t.Fatal("no accuracy index")
		}
		return *sv.AccIndex
	}
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestSubframe2))
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPatch(bcnav1TestPage3, bcnav1TestField{15, 5, 21})))
	if got := index(); got != 21<<11 {
		t.Fatalf("after page 3 = %#x, want SISAIoe 21 alone", got)
	}
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPage2)) // SISAIoc 30/7/7
	if got := index(); got != 21<<11|30<<6|7<<3|7 {
		t.Fatalf("after page 2 = %#x, want SISAIoe kept", got)
	}
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPatch(bcnav1TestPage3, bcnav1TestField{15, 5, 4})))
	if got := index(); got != 4<<11|30<<6|7<<3|7 {
		t.Fatalf("after another page 3 = %#x, want SISAIoc kept", got)
	}
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPage1)) // both: 0 and 30/7/7
	if got := index(); got != 30<<6|7<<3|7 {
		t.Fatalf("after page 1 = %#x", got)
	}
}

func TestBCNAV1ChangeoverAndClockRefresh(t *testing.T) {
	s := New(4)
	at := bcnav1TestTime
	row := func(now time.Time) FeedSV { return s.FeedSVs(now)["C30@6"] }
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestSubframe2))
	first := row(at)
	if first.IOD == nil || *first.IOD != 13 || first.OrbitDiscoM != nil {
		t.Fatalf("first set: iod %v, discontinuity %v", first.IOD, first.OrbitDiscoM)
	}

	// The same set again changes nothing.
	s.Apply(bcnav1TestFrame("x20", 30, at.Add(18*time.Second), bcnav1TestSubframe2))
	if again := row(at); *again.IOD != 13 || again.OrbitDiscoM != nil {
		t.Fatalf("repeat: iod %v, discontinuity %v", *again.IOD, again.OrbitDiscoM)
	}

	// A clock refresh under the same ephemeris: a new IODC and a0 one unit higher.
	refresh := bcnav1TestPatch(bcnav1TestSubframe2, bcnav1TestField{21, 10, 14}, bcnav1TestField{475, 25, 9987288})
	s.Apply(bcnav1TestFrame("x20", 30, at.Add(36*time.Second), refresh))
	refreshed := row(at)
	if *refreshed.IOD != 13 || refreshed.Af0 == nil || *refreshed.Af0 == *first.Af0 || refreshed.OrbitDiscoM != nil {
		t.Fatalf("clock refresh: iod %d, af0 %v (was %v), discontinuity %v", *refreshed.IOD, *refreshed.Af0, *first.Af0, refreshed.OrbitDiscoM)
	}
	if want := 9987288.0 / (1 << 34); *refreshed.Af0 != want {
		t.Errorf("af0 = %.17g, want %.17g", *refreshed.Af0, want)
	}

	// An ephemeris changeover an hour later: IODE 14, toe one hour on, and the
	// mean anomaly advanced by the hour's motion plus a small step.
	next := bcnav1TestPatch(refresh, bcnav1TestField{31, 8, 14}, bcnav1TestField{39, 11, 1512},
		bcnav1TestField{143, 33, uint64(bcnav1TestMeanAnomaly(t) + 706_400_000)})
	later := at.Add(time.Hour)
	s.Apply(bcnav1TestFrame("x20", 30, later, next))
	changed := row(later)
	if *changed.IOD != 14 {
		t.Fatalf("changeover: iod %d, want 14", *changed.IOD)
	}
	if changed.OrbitDiscoM == nil || changed.TimeDiscoNs == nil {
		t.Fatalf("changeover measured no discontinuity: orbit %v, time %v", changed.OrbitDiscoM, changed.TimeDiscoNs)
	}
}

// bcnav1TestMeanAnomaly is the captured subframe 2's raw 33-bit M0.
func bcnav1TestMeanAnomaly(t *testing.T) int64 {
	t.Helper()
	buf := make([]byte, 76)
	for i, w := range bcnav1TestSubframe2 {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	v, err := frame.NewBitReaderN(buf, 600).Bits(143, 33)
	if err != nil {
		t.Fatal(err)
	}
	return int64(v)
}

// A reconnecting station replays its spool: an older set arriving later must
// not replace the live one.
func TestBCNAV1ReplayedSetDoesNotReplaceTheLiveOne(t *testing.T) {
	s := New(4)
	at := bcnav1TestTime
	newer := bcnav1TestPatch(bcnav1TestSubframe2, bcnav1TestField{31, 8, 14}, bcnav1TestField{21, 10, 14})
	s.Apply(bcnav1TestFrame("live", 30, at, newer))
	stale := metrics.DecodeErrorsTotal.WithLabelValues("3", "stale_replay")
	before := testutil.ToFloat64(stale)
	s.Apply(bcnav1TestFrame("replay", 30, at.Add(-20*time.Minute), bcnav1TestSubframe2))
	if got := testutil.ToFloat64(stale) - before; got != 1 {
		t.Errorf("stale_replay counted = %v, want 1", got)
	}
	if sv := s.FeedSVs(at)["C30@6"]; sv.IOD == nil || *sv.IOD != 14 {
		t.Errorf("iod after the replay = %v, want the live 14", sv.IOD)
	}
}

func TestBCNAV1RejectedFramesAreCounted(t *testing.T) {
	s := New(4)
	at := bcnav1TestTime
	crc := metrics.NavCRCFailTotal.WithLabelValues("3", "6", "x20")
	malformed := metrics.DecodeErrorsTotal.WithLabelValues("3", "bcnav1")
	crcBefore, malformedBefore := testutil.ToFloat64(crc), testutil.ToFloat64(malformed)

	flip := func(words []uint32, bit int) []uint32 {
		out := append([]uint32(nil), words...)
		out[bit/32] ^= 1 << (31 - bit%32)
		return out
	}
	s.Apply(bcnav1TestFrame("x20", 30, at, flip(bcnav1TestSubframe1, 40))) // not a codeword
	s.Apply(bcnav1TestFrame("x20", 30, at, flip(bcnav1TestSubframe2, 100)))
	s.Apply(bcnav1TestFrame("x20", 30, at, flip(bcnav1TestPage1, 100)))
	if got := testutil.ToFloat64(crc) - crcBefore; got != 3 {
		t.Errorf("check failures counted = %v, want 3", got)
	}
	s.Apply(bcnav1TestFrame("x20", 30, at, make([]uint32, 10)))                                              // no subframe has ten words
	s.Apply(bcnav1TestFrame("x20", 30, at, bcnav1TestPatch(bcnav1TestSubframe2, bcnav1TestField{50, 2, 0}))) // reserved orbit type
	if got := testutil.ToFloat64(malformed) - malformedBefore; got != 2 {
		t.Errorf("malformed frames counted = %v, want 2", got)
	}
	if rows := s.FeedSVs(at); len(rows) != 0 {
		t.Errorf("rejected frames made rows: %v", rows)
	}
}

// An audience projection serves the row and reports no metrics of its own.
func TestBCNAV1Projection(t *testing.T) {
	s := NewProjection(4)
	decoded := metrics.DecodeTotal.WithLabelValues("3", "bcnav1")
	mismatch := metrics.DecodeErrorsTotal.WithLabelValues("3", "prn_mismatch")
	decodedBefore, mismatchBefore := testutil.ToFloat64(decoded), testutil.ToFloat64(mismatch)
	s.Apply(bcnav1TestFrame("x20", 30, bcnav1TestTime, bcnav1TestSubframe2))
	s.Apply(bcnav1TestFrame("x20", 30, bcnav1TestTime, bcnav1TestPage1))
	s.Apply(bcnav1TestFrame("x20", 31, bcnav1TestTime, bcnav1TestSubframe1))
	if testutil.ToFloat64(decoded) != decodedBefore || testutil.ToFloat64(mismatch) != mismatchBefore {
		t.Error("a projection reported B-CNAV1 metrics")
	}
	if sv, ok := s.FeedSVs(bcnav1TestTime)["C30@6"]; !ok || sv.HealthCode != 1 || sv.IOD == nil {
		t.Errorf("projection row = %+v, present %v", sv, ok)
	}
}
