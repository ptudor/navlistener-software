package state

import (
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// The two worked examples of GAL-HAS-SIS-ICD 1.0 Annex D (gnss/frame holds the
// pages and checks the decoding). The first, at time of hour 0, defines mask 0
// for 31 GPS and 22 Galileo satellites with orbit corrections, code biases and
// phase biases; the second, at time of hour 7, is the clock set for that mask.
const (
	hasICDSlowMessage  = "000cc00b20ffdfffff008100f7ffff7df55ffdfe0beee8a79a41241000a6000a01a01280400200200113fbc041febbf00080080042ff6822fea21807c193f7598035fd7f6a2f00080080016ff90287e7967f702580587fee217a10c9dfcc0e7f651df577d981603ffe4147f903ff9df7805c15ff9fdcff8008004004000a002407ff9d7c07df7ffe2b5fdcee305519011fd7fd24479f00500e8e7edc31401c43fdb02304007fe5030ff1ac40020020000200100100077fec06e00141feb02afcb2c400200200043ff5f6c022097f7c0e3f4412ff4fe1ff8825fe8ffcff0048081fe3fda097f4c04bf3812fe5ff27f0025fc6ff5ff40480edfa601c08ffe8023fcc0f00b00b80a825fdf00fff704bf71ffffdc097fb400c00812fe781a7f8025fe602203204801001a01607ffd006404012fec00e000825fc7fe500c04bff405605c08804004403012fe27feffbf0bb23dc94458ef0420afe1fa61544abda77c130444320a1104303d3f76f65fbbee7ccf5fe6bddf8bfcff479b7a5f1dc3bf3fce1243b44e90d1784ac350b2f29f2bd607b1a1e7bb207519201003807069f8feb7cf00c0d42d85b061f33d2fa7fa00fc3506a02015c4b09409bf07cbf950400641582a04fc8f40e88d2dd9f73efbdc40080400407c198588ad0e9f43d67aef9009c220420cdefbc9f90f920f0338660401a45a0b411a0841c8380c206c1882d0121243e87d02bf27d1fa2fc6184518a50dcb000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008004002001000800400200100080040020010008002aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hasICDClockMessage = "0072000b58afe4002d03000acd5826ae3000aaa5532b15581aaa572aa175b8800516e941454a28550ebd5556aa8c002001546a92c002c08020fd6ff200bbfe4fe2fec41020210207ff7f85ff8007002bfe202d000ffbc052044febaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// hasTestStart is a reception time ten seconds into a Galileo System Time
// hour: GST runs 18 s ahead of UTC and both hours start together otherwise.
var hasTestStart = time.Unix(1_700_002_800-18+10, 0)

func hasTestMessage(t *testing.T, message string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(message)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// hasTestFrame is the frame a u-blox receiver delivers for one E6-B page.
func hasTestFrame(t *testing.T, source string, at time.Time, sv int, page frame.GalileoCNAV) *ingest.RawFrame {
	t.Helper()
	words, ok := frame.EncodeGalileoCNAV(page)
	if !ok {
		t.Fatalf("page %+v cannot be encoded", page)
	}
	return &ingest.RawFrame{Recv: at, Source: source, GnssID: gnss.Galileo, SvID: sv, SigID: hasSignal, Words: words}
}

// hasTestSend delivers the given rows of a message from one station, one page
// a second from satellite sv, and returns the time after the last.
func hasTestSend(t *testing.T, s *Store, source string, at time.Time, sv, messageID int, message []byte, pageIDs ...int) time.Time {
	t.Helper()
	for _, id := range pageIDs {
		octets, err := frame.EncodeHASPage(message, id)
		if err != nil {
			t.Fatalf("page %d: %v", id, err)
		}
		s.Apply(hasTestFrame(t, source, at, sv, frame.GalileoCNAV{Status: frame.HASStatusOperational, MessageType: 1,
			MessageID: messageID, MessageSize: len(message) / frame.HASPageOctets, PageID: id, Encoded: octets}))
		at = at.Add(time.Second)
	}
	return at
}

func hasTestResult(result string) float64 {
	return testutil.ToFloat64(metrics.HASMessagesTotal.WithLabelValues(result))
}

var hasSlowPages = []int{40, 41, 42, 43, 44, 45, 46, 200, 201, 202, 203, 204, 205, 206, 207}

func TestHASMessagesAssembleFromRelayedPages(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	decoded := hasTestResult("decoded")

	// Two satellites relay different rows of the slow message; a third sends
	// dummy pages. The message completes with its fifteenth different row.
	at := hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages[:7]...)
	s.Apply(hasTestFrame(t, "x20", at, 5, frame.GalileoCNAV{Dummy: true}))
	if feed := s.FeedHAS(at); feed == nil || feed.LastMessage != nil || len(feed.Satellites) != 0 || feed.MaskID != nil {
		t.Fatalf("feed before the message completes = %+v", feed)
	}
	at = hasTestSend(t, s, "x20", at, 36, 15, slow, hasSlowPages[7:]...)
	at = hasTestSend(t, s, "x20", at, 2, 16, clock, 100, 101)
	if got := hasTestResult("decoded") - decoded; got != 2 {
		t.Fatalf("%v messages decoded, want 2", got)
	}

	feed := s.FeedHAS(at)
	if feed == nil || feed.Status != "operational" || feed.LastPageS != 1 || feed.LastMessage == nil || *feed.LastMessageS != 1 {
		t.Fatalf("feed = %+v", feed)
	}
	if feed.MaskID == nil || *feed.MaskID != 0 || *feed.IODSetID != 11 {
		t.Fatalf("mask %v, IOD set %v", feed.MaskID, feed.IODSetID)
	}
	if len(feed.Relays) != 3 || !feed.Relays["E02"].Data || feed.Relays["E02"].Status != "operational" ||
		!feed.Relays["E36"].Data || feed.Relays["E05"].Data || feed.Relays["E05"].LastDataS != nil || feed.Relays["E05"].Status != "" {
		t.Fatalf("relays = %+v", feed.Relays)
	}
	// The reference times are the hour's second 0 and second 7; reception began at second 10.
	hour := hasTestStart.Unix() - 10
	if feed.Orbit == nil || feed.Orbit.Time != hour || feed.Orbit.ValidityS != 300 || feed.Orbit.MaskID != 0 || feed.Orbit.IODSetID != 11 ||
		feed.Clock == nil || feed.Clock.Time != hour+7 || feed.Clock.ValidityS != 60 ||
		feed.CodeBias == nil || feed.CodeBias.ValidityS != 3600 || feed.PhaseBias == nil || feed.PhaseBias.ValidityS != 60 {
		t.Fatalf("blocks: orbit %+v clock %+v code %+v phase %+v", feed.Orbit, feed.Clock, feed.CodeBias, feed.PhaseBias)
	}
	if len(feed.Systems) != 2 || feed.Systems[0].GnssID != 0 || feed.Systems[0].Satellites != 31 ||
		len(feed.Systems[0].Signals) != 2 || feed.Systems[0].Signals[0] != "L1 C/A" || feed.Systems[0].Signals[1] != "L2 CL" ||
		feed.Systems[1].GnssID != 2 || feed.Systems[1].Satellites != 22 || feed.Systems[1].Signals[3] != "E6-C" {
		t.Fatalf("systems = %+v", feed.Systems)
	}
	if len(feed.Satellites) != 53 {
		t.Fatalf("%d satellites", len(feed.Satellites))
	}
	// Annex D: G01 orbit and biases, and its clock of −6.41 m at three times the unit.
	g01 := feed.Satellites["G01"]
	if g01.GnssID != 0 || g01.SvID != 1 || *g01.IODRef != 96 || g01.OrbitState != "ok" || *g01.RadialM != 0.05 ||
		*g01.InTrackM != 0.416 || *g01.CrossTrackM != 0.296 || g01.ClockState != "ok" || *g01.ClockM != -19.23 ||
		g01.CodeBiasM["L1 C/A"] != 3.74 || g01.CodeBiasM["L2 CL"] != 5.72 || g01.PhaseBiasCycles != nil {
		t.Fatalf("G01 = %+v", g01)
	}
	// G02 has a reference issue of data and no values: the service sent them as not available.
	g02 := feed.Satellites["G02"]
	if *g02.IODRef != 0 || g02.OrbitState != "not_available" || g02.RadialM != nil || g02.ClockState != "not_available" ||
		g02.ClockM != nil || len(g02.CodeBiasM) != 1 || g02.CodeBiasM["L1 C/A"] != -4.38 {
		t.Fatalf("G02 = %+v", g02)
	}
	e36 := feed.Satellites["E36"]
	if e36.GnssID != 2 || *e36.IODRef != 18 || *e36.RadialM != -0.15 || *e36.InTrackM != -0.024 || *e36.CrossTrackM != -0.072 ||
		*e36.ClockM != -0.1025 || e36.CodeBiasM["E1-C"] != 1.94 || e36.CodeBiasM["E6-C"] != 2.2 {
		t.Fatalf("E36 = %+v", e36)
	}

	// Every page, dummy included, is the station's reception of E6 from that
	// satellite: a capability and a satellite row, with no health claimed.
	var pages uint64
	for _, c := range s.FeedStationCapabilities(at)["x20"] {
		if c.Gnss == 2 && c.Sig == hasSignal {
			pages = c.Count
		}
	}
	if pages != 18 {
		t.Fatalf("E6-B capability counts %d pages, want 18", pages)
	}
	for _, name := range []string{"E02@8", "E05@8", "E36@8"} {
		if row, ok := s.FeedSVs(at)[name]; !ok || row.HealthCode != 0 || row.SigID != hasSignal {
			t.Fatalf("satellite row %s = %+v (present %v)", name, row, ok)
		}
	}
}

func TestHASBlocksAreServedOnlyWhileValid(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	at := hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages...)
	hasTestSend(t, s, "x20", at, 2, 16, clock, 100, 101)
	hour := time.Unix(hasTestStart.Unix()-10, 0)

	// The clock set holds 60 s from second 7 and the phase biases 60 s from second 0.
	feed := s.FeedHAS(hour.Add(67 * time.Second))
	if feed.Clock == nil || feed.PhaseBias != nil || feed.Satellites["G01"].ClockM == nil {
		t.Fatalf("at 67 s: clock %+v phase %+v", feed.Clock, feed.PhaseBias)
	}
	feed = s.FeedHAS(hour.Add(68 * time.Second))
	if feed.Clock != nil || feed.Orbit == nil || feed.Satellites["G01"].ClockM != nil || feed.Satellites["G01"].ClockState != "" ||
		feed.Satellites["G01"].RadialM == nil {
		t.Fatalf("at 68 s: clock %+v, G01 %+v", feed.Clock, feed.Satellites["G01"])
	}
	// Past the orbit's 300 s only the code biases, valid an hour, remain.
	feed = s.FeedHAS(hour.Add(301 * time.Second))
	if feed.Orbit != nil || feed.CodeBias == nil || feed.Satellites["G01"].IODRef != nil || len(feed.Satellites["G01"].CodeBiasM) != 2 {
		t.Fatalf("at 301 s: orbit %+v, G01 %+v", feed.Orbit, feed.Satellites["G01"])
	}
	// The summary outlives the corrections and the relays, then goes too.
	late := hasTestStart.Add(2 * time.Hour)
	s.ExpireStations(late)
	feed = s.FeedHAS(late)
	if feed == nil || feed.Status != "operational" || len(feed.Relays) != 0 || len(feed.Satellites) != 0 || feed.CodeBias != nil ||
		len(feed.Systems) != 0 || feed.LastPageS < 7000 {
		t.Fatalf("after two hours: %+v", feed)
	}
	if len(s.has.orbits) != 0 || len(s.has.clocks) != 0 || len(s.has.masks) != 0 || len(s.has.streams) != 0 || s.has.codes != nil {
		t.Fatalf("expiry left corrections in RAM: %+v", s.has)
	}
	if feed := s.FeedHAS(hasTestStart.Add(hasRetain + time.Hour)); feed != nil {
		t.Fatalf("feed a day later = %+v", feed)
	}
}

// A clock message names its satellites only through a mask. Until that mask
// has been received the message is recovered and cannot be read.
func TestHASClockWaitsForItsMask(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	pending, decoded := hasTestResult("mask_pending"), hasTestResult("decoded")

	at := hasTestSend(t, s, "x20", hasTestStart, 2, 16, clock, 100, 101)
	if hasTestResult("mask_pending")-pending != 1 || hasTestResult("decoded") != decoded {
		t.Fatal("a clock message without its mask was not held as pending")
	}
	if feed := s.FeedHAS(at); feed == nil || feed.Clock != nil || feed.LastMessage != nil || len(feed.Satellites) != 0 {
		t.Fatalf("feed = %+v", feed)
	}
	at = hasTestSend(t, s, "x20", at, 2, 15, slow, hasSlowPages...)
	at = hasTestSend(t, s, "x20", at, 2, 17, clock, 102, 103)
	if hasTestResult("decoded")-decoded != 2 {
		t.Fatal("the clock message after the mask was not decoded")
	}
	if feed := s.FeedHAS(at); feed.Clock == nil || *feed.Satellites["E01"].ClockM != 0.08 {
		t.Fatalf("feed = %+v", feed)
	}
}

// A Mask ID names one definition for 30 minutes. A message that arrives later
// under the same ID must wait for the mask to be sent again.
func TestHASMaskExpires(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages...)
	pending := hasTestResult("mask_pending")

	// 29 minutes on, at second 10 of the hour's 30th minute: the clock message's
	// time of hour 7 resolves to the hour's start, 30 min 7 s... within reach.
	within := hasTestStart.Add(29 * time.Minute)
	hasTestSend(t, s, "x20", within, 2, 16, clock, 100, 101)
	if hasTestResult("mask_pending") != pending {
		t.Fatal("a clock message inside the mask's 30 minutes was not read")
	}
	// An hour later the same ID may name other satellites.
	later := hasTestStart.Add(time.Hour)
	hasTestSend(t, s, "x20", later, 2, 17, clock, 100, 101)
	if hasTestResult("mask_pending")-pending != 1 {
		t.Fatal("a clock message was read against a mask an hour old")
	}
}

// Pages are told apart by station. Two stations each holding half of a message
// do not make one; a message ID met again after the timeout is a new message.
func TestHASPagesAreAssembledPerStation(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	at := hasTestSend(t, s, "a", hasTestStart, 2, 15, slow, hasSlowPages...)
	decoded, incomplete := hasTestResult("decoded"), hasTestResult("incomplete")

	hasTestSend(t, s, "a", at, 2, 16, clock, 100)
	hasTestSend(t, s, "b", at, 2, 16, clock, 101)
	if hasTestResult("decoded") != decoded {
		t.Fatal("pages of two stations were combined")
	}
	// The anonymous public bucket merges stations under one source; the
	// observer behind each frame still separates their pages.
	anonymous := func(observer string, pageID int) {
		octets, _ := frame.EncodeHASPage(clock, pageID)
		f := hasTestFrame(t, "bucket", at, 2, frame.GalileoCNAV{Status: frame.HASStatusOperational, MessageType: 1,
			MessageID: 18, MessageSize: 2, PageID: pageID, Encoded: octets})
		f.Observer = identity.ObserverContext{ObserverID: observer}
		s.Apply(f)
	}
	anonymous("one", 100)
	anonymous("two", 101)
	if hasTestResult("decoded") != decoded {
		t.Fatal("pages of two observers in one bucket were combined")
	}
	anonymous("one", 101)
	if hasTestResult("decoded")-decoded != 1 {
		t.Fatal("one observer's two pages did not make the message")
	}

	// Station a's first page is 151 s old when its second arrives: by then the
	// ID belongs to another message.
	hasTestSend(t, s, "a", at.Add(hasMessageTimeout+time.Second), 2, 16, clock, 101)
	if hasTestResult("decoded")-decoded != 1 || hasTestResult("incomplete")-incomplete != 1 {
		t.Fatalf("decoded %v, incomplete %v", hasTestResult("decoded")-decoded, hasTestResult("incomplete")-incomplete)
	}
}

// A page that disagrees with the message already recovered under its ID starts
// a new message; pages that agree are only counted as reception.
func TestHASLaterPagesAreCheckedAgainstTheMessage(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	at := hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages...)
	at = hasTestSend(t, s, "x20", at, 2, 16, clock, 100, 101)
	decoded, inconsistent := hasTestResult("decoded"), hasTestResult("inconsistent")

	at = hasTestSend(t, s, "x20", at, 36, 16, clock, 100, 150, 255)
	if hasTestResult("decoded") != decoded || hasTestResult("inconsistent") != inconsistent {
		t.Fatal("further pages of a recovered message changed its state")
	}
	// The same ID and size now carry other content.
	other := append([]byte(nil), clock...)
	other[1] = other[1]&0x0F | 0x80 // time of hour 7 → 8
	at = hasTestSend(t, s, "x20", at, 36, 16, other, 60)
	if hasTestResult("inconsistent")-inconsistent != 1 {
		t.Fatal("a page of another message was not noticed")
	}
	hasTestSend(t, s, "x20", at, 36, 16, other, 61)
	if hasTestResult("decoded")-decoded != 1 {
		t.Fatal("the message that took the ID over was not decoded")
	}
	if feed := s.FeedHAS(at); feed.Clock.Time != hasTestStart.Unix()-10+8 {
		t.Fatalf("clock block time = %d", feed.Clock.Time)
	}
}

// Orbit and clock corrections relate only within one mask and one set of
// reference issues of data. When the service moves to a new set, what is left
// of the old one is not shown beside it.
func TestHASServesOneSetOfCorrections(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	at := hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages...)
	at = hasTestSend(t, s, "x20", at, 2, 16, clock, 100, 101)
	if feed := s.FeedHAS(at); feed.Orbit == nil || feed.Clock == nil || *feed.IODSetID != 11 {
		t.Fatalf("feed = %+v", feed)
	}

	// The next clock set, a second later in the hour, is for reference set 12.
	next := append([]byte(nil), clock...)
	next[1] = next[1]&0x0F | 0x80 // time of hour 7 → 8
	next[3] = next[3]&0xE0 | 12   // IOD Set ID 11 → 12
	at = hasTestSend(t, s, "x20", at, 2, 17, next, 100, 101)
	feed := s.FeedHAS(at)
	if *feed.IODSetID != 12 || feed.Orbit != nil || feed.Clock == nil || feed.Clock.IODSetID != 12 || feed.CodeBias == nil {
		t.Fatalf("after the new set's clock: orbit %+v, clock %+v, code %+v", feed.Orbit, feed.Clock, feed.CodeBias)
	}
	g01 := feed.Satellites["G01"]
	if g01.IODRef != nil || g01.RadialM != nil || g01.ClockM == nil || len(g01.CodeBiasM) != 2 {
		t.Fatalf("G01 = %+v", g01)
	}
	// The old set's orbit message, delivered late by another station, stays out.
	at = hasTestSend(t, s, "late", at, 2, 15, slow, hasSlowPages...)
	if feed := s.FeedHAS(at); feed.Orbit != nil || *feed.IODSetID != 12 {
		t.Fatalf("a superseded orbit block returned: %+v", feed.Orbit)
	}
}

func TestHASDoNotUseDiscardsAndRecovers(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	at := hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages...)
	at = hasTestSend(t, s, "x20", at, 2, 16, clock, 100, 101)
	decoded := hasTestResult("decoded")

	octets, _ := frame.EncodeHASPage(clock, 102)
	s.Apply(hasTestFrame(t, "x20", at, 36, frame.GalileoCNAV{Status: frame.HASStatusDoNotUse, MessageType: 1,
		MessageID: 17, MessageSize: 2, PageID: 102, Encoded: octets}))
	feed := s.FeedHAS(at)
	if feed.Status != "do_not_use" || feed.Orbit != nil || feed.Clock != nil || len(feed.Satellites) != 0 || feed.MaskID != nil ||
		feed.Relays["E36"].Status != "do_not_use" {
		t.Fatalf("feed after a do-not-use page = %+v", feed)
	}
	// Operational pages inside the minute are received and not assembled, and
	// the status stays held although the newest page says operational.
	at = hasTestSend(t, s, "x20", at.Add(time.Second), 2, 15, slow, hasSlowPages...)
	if hasTestResult("decoded") != decoded {
		t.Fatal("a message was assembled inside the do-not-use hold")
	}
	if feed := s.FeedHAS(at); feed.Status != "do_not_use" || feed.Relays["E02"].Status != "operational" {
		t.Fatalf("feed inside the hold = %+v", feed)
	}
	// After it, the service is read again with nothing asked of an operator.
	at = hasTestSend(t, s, "x20", at.Add(hasDoNotUseHold), 2, 18, slow, hasSlowPages...)
	if hasTestResult("decoded")-decoded != 1 {
		t.Fatal("the service did not recover after the hold")
	}
	if feed := s.FeedHAS(at); feed.Status != "operational" || feed.Orbit == nil {
		t.Fatalf("feed after the hold = %+v", feed)
	}
}

func TestHASRejectedPagesAreCounted(t *testing.T) {
	s := New(4)
	clock := hasTestMessage(t, hasICDClockMessage)
	count := func(kind string) float64 {
		return testutil.ToFloat64(metrics.DecodeErrorsTotal.WithLabelValues("2", kind))
	}
	crc := func() float64 {
		return testutil.ToFloat64(metrics.NavCRCFailTotal.WithLabelValues("2", "8", "x20"))
	}
	reserved, pageID, short, failed := count("has_reserved"), count("has_page_id"), count("has"), crc()
	unsupported, data := count("unsupported"), testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("2", "has_page"))

	octets, _ := frame.EncodeHASPage(clock, 100)
	good := frame.GalileoCNAV{Status: frame.HASStatusOperational, MessageType: 1, MessageID: 3, MessageSize: 2, PageID: 100, Encoded: octets}
	// A reserved message type, and a row from the message's unsent zero fill.
	other := good
	other.MessageType = 2
	s.Apply(hasTestFrame(t, "x20", hasTestStart, 2, other))
	other = good
	other.PageID = 3
	s.Apply(hasTestFrame(t, "x20", hasTestStart, 2, other))
	// A page with one bit wrong, and one cut short.
	corrupt := hasTestFrame(t, "x20", hasTestStart, 2, good)
	corrupt.Words[5] ^= 1
	s.Apply(corrupt)
	cut := hasTestFrame(t, "x20", hasTestStart, 2, good)
	cut.Words = cut.Words[:15]
	s.Apply(cut)

	if count("has_reserved")-reserved != 1 || count("has_page_id")-pageID != 1 || count("has")-short != 1 || crc()-failed != 1 {
		t.Fatalf("reserved %v, page id %v, short %v, crc %v", count("has_reserved")-reserved, count("has_page_id")-pageID, count("has")-short, crc()-failed)
	}
	if count("unsupported") != unsupported {
		t.Fatal("an E6-B page was counted as unsupported")
	}
	// The two pages that passed their checksum are reception; the others are not.
	if got := testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("2", "has_page")) - data; got != 2 {
		t.Fatalf("%v data pages counted", got)
	}
	if _, ok := s.FeedSVs(hasTestStart)["E02@8"]; !ok {
		t.Fatal("no E6 row for the satellite")
	}
	if feed := s.FeedHAS(hasTestStart); feed == nil || feed.LastMessage != nil {
		t.Fatalf("feed = %+v", feed)
	}
}

// A projected store keeps its own service state from the frames it is given
// and reports nothing to the collector's metrics; a reset withdraws it all.
func TestHASProjectionAndReset(t *testing.T) {
	s := NewProjection(4)
	slow := hasTestMessage(t, hasICDSlowMessage)
	decoded, pages := hasTestResult("decoded"), testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("2", "has_page"))
	at := hasTestSend(t, s, "x20", hasTestStart, 2, 15, slow, hasSlowPages...)
	s.ExpireStations(at)
	if hasTestResult("decoded") != decoded || testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("2", "has_page")) != pages {
		t.Fatal("a projection reported HAS metrics")
	}
	if feed := s.FeedHAS(at); feed == nil || len(feed.Satellites) != 53 {
		t.Fatalf("projection feed = %+v", feed)
	}
	s.Reset()
	if feed := s.FeedHAS(at); feed != nil {
		t.Fatalf("feed after reset = %+v", feed)
	}
}

// Stations deliver pages while the feeds are read, entries expire and an
// audience is reset: the race detector checks the service's own lock.
func TestHASConcurrentUse(t *testing.T) {
	s := New(4)
	slow, clock := hasTestMessage(t, hasICDSlowMessage), hasTestMessage(t, hasICDClockMessage)
	var wg sync.WaitGroup
	for _, source := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			at := hasTestStart
			for round := 0; round < 20; round++ {
				at = hasTestSend(t, s, source, at, 2, 15, slow, hasSlowPages...)
				at = hasTestSend(t, s, source, at, 36, 16, clock, 100+round, 180+round)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			at := hasTestStart.Add(time.Duration(i) * time.Second)
			s.FeedHAS(at)
			s.FeedSVs(at)
			s.ExpireStations(at)
			if i%50 == 49 {
				s.Reset()
			}
		}
	}()
	wg.Wait()
	// Whatever the interleaving left, a complete delivery in the next hour is served.
	at := hasTestSend(t, s, "a", hasTestStart.Add(time.Hour), 2, 20, slow, hasSlowPages...)
	if feed := s.FeedHAS(at); feed == nil || feed.Orbit == nil || len(feed.Satellites) != 53 {
		t.Fatalf("feed after concurrent use = %+v", feed)
	}
}

func TestHASReferenceTime(t *testing.T) {
	hour := time.Unix(1_700_002_800-18, 0) // a GST hour's first second
	for _, c := range []struct {
		received time.Duration // into the hour
		toh      int
		want     time.Duration
	}{
		{10 * time.Second, 0, 0},
		{10 * time.Second, 10, 10 * time.Second},
		{3599 * time.Second, 3550, 3550 * time.Second},
		// Just after the hour turns, a message of the hour before.
		{5 * time.Second, 3590, -10 * time.Second},
		{20 * time.Minute, 3000, -10 * time.Minute},
		// A station clock up to five minutes behind: the message is of this hour.
		{10 * time.Second, 12, 12 * time.Second},
		{10 * time.Second, 309, 309 * time.Second},
		{10 * time.Second, 311, 311*time.Second - time.Hour},
		{3590 * time.Second, 5, time.Hour + 5*time.Second},
	} {
		if got := hasReferenceTime(hour.Add(c.received), c.toh); !got.Equal(hour.Add(c.want)) {
			t.Errorf("received %v into the hour, time of hour %d: reference %v, want %v", c.received, c.toh, got.Sub(hour), c.want)
		}
	}
}
