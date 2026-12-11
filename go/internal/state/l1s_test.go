package state

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// Messages of QZS-2 (J02) as a ZED-X20P delivered them from l1sTestStart
// (gnss/frame/qzss_l1s_test.go holds the same words and their values): the PRN
// mask of eleven GPS and three QZSS satellites, its issue message, the
// corrections of Sapporo (station 0) and Tanegashima (9), the three station
// messages, a marine report and a DCX message.
var (
	l1sTestStart = time.Unix(1796967825, 0).UTC() // 2026-12-11 05:43:45 UTC

	l1sTestMask        = []uint32{0x9ac25381, 0x40720000, 0x00006200, 0x00000000, 0x00000000, 0x00000000, 0x00000000, 0x377a9800}
	l1sTestIssue       = []uint32{0x53c6fffc, 0x00ad5c62, 0x665c8bb8, 0x1874324e, 0x6a6a6a00, 0x00000000, 0x00000001, 0x2030cf80}
	l1sTestCorrection0 = []uint32{0xc6ca802b, 0xde00fb6f, 0xca040ff9, 0x02d049fe, 0x2064f7c0, 0x10000000, 0x00000000, 0x15ddb580}
	l1sTestCorrection9 = []uint32{0x9aca892f, 0xde00ffd0, 0x03fc803f, 0xf6301605, 0xefdf070f, 0x9d035000, 0x00000000, 0x15901bc0}
	l1sTestStations0   = []uint32{0x53bc0436, 0xc51f0304, 0xef3141c1, 0x8339284f, 0xd8514e38, 0x10ba0c63, 0x63c3ea06, 0x3b265140}
	l1sTestStations7   = []uint32{0x53bc735a, 0xc3688320, 0xd270c060, 0xc92fbc31, 0xd0428b1a, 0x0b7a0cb2, 0x8dc27a84, 0x12c15cc0}
	l1sTestStations12  = []uint32{0x53bcc26a, 0x42058434, 0x98507221, 0x0e2a5454, 0xf84fc000, 0x000003f0, 0x00000000, 0x0ea04d80}
	l1sTestReport      = []uint32{0x53adf62c, 0x51800547, 0xe4a97855, 0x2f32abc7, 0x00000000, 0x00000000, 0x00000013, 0x94582440}
	l1sTestDCX         = []uint32{0x9ab0600d, 0xe0000000, 0x00000000, 0x00000000, 0x00000000, 0x00000000, 0x00000002, 0x5cf4fbc0}

	// The mask's satellites, in its order.
	l1sTestMaskNames = []string{"G02", "G04", "G07", "G08", "G09", "G16", "G18", "G26", "G27", "G28", "G31", "J02", "J03", "J07"}
)

// l1sTestField is a field of an L1S message, by bit position in the message.
type l1sTestField struct {
	start, bits int
	value       uint64
}

// l1sTestEdit returns words with fields overwritten and the CRC-24Q made to
// match again. With nil words it starts from an empty message with a preamble.
func l1sTestEdit(words []uint32, fields ...l1sTestField) []uint32 {
	buf := make([]byte, 32)
	for i, w := range words {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	if words == nil {
		buf[0] = 0x53
	}
	put := func(f l1sTestField) {
		for i := 0; i < f.bits; i++ {
			bit, mask := f.start+i, byte(0x80)>>((f.start+i)%8)
			buf[bit/8] &^= mask
			if f.value>>(f.bits-1-i)&1 != 0 {
				buf[bit/8] |= mask
			}
		}
	}
	for _, f := range fields {
		put(f)
	}
	put(l1sTestField{226, 24, uint64(frame.CRC24QBits(buf, 0, 226))})
	out := make([]uint32, 8)
	for i := range out {
		out[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return out
}

// l1sTestMessage builds a message of a type from nothing but its fields.
func l1sTestMessage(messageType int, fields ...l1sTestField) []uint32 {
	return l1sTestEdit(nil, append([]l1sTestField{{8, 6, uint64(messageType)}}, fields...)...)
}

func l1sTestFrame(source string, sv int, at time.Time, words []uint32) *ingest.RawFrame {
	return &ingest.RawFrame{Source: source, GnssID: gnss.QZSS, SvID: sv, SigID: l1sSignal, Recv: at, Words: words}
}

// l1sTestSend delivers words from one satellite a second apart and returns the
// time of the last.
func l1sTestSend(s *Store, source string, sv int, at time.Time, messages ...[]uint32) time.Time {
	for i, words := range messages {
		s.Apply(l1sTestFrame(source, sv, at.Add(time.Duration(i)*time.Second), words))
	}
	return at.Add(time.Duration(len(messages)-1) * time.Second)
}

func l1sTestAll() [][]uint32 {
	return [][]uint32{l1sTestMask, l1sTestIssue, l1sTestCorrection0, l1sTestCorrection9,
		l1sTestStations0, l1sTestStations7, l1sTestStations12, l1sTestReport, l1sTestDCX}
}

func TestL1SFeedFromCapturedMessages(t *testing.T) {
	s := New(4)
	last := l1sTestSend(s, "x20", 2, l1sTestStart, l1sTestAll()...)
	now := last.Add(2 * time.Second)
	feed := s.FeedL1S(now)
	if feed == nil {
		t.Fatal("no feed")
	}
	if feed.LastMessage != last.Unix() || feed.LastMessageS != 2 {
		t.Errorf("last message = %d, %d s ago", feed.LastMessage, feed.LastMessageS)
	}

	relay, ok := feed.Relays["J02"]
	if !ok || len(feed.Relays) != 1 {
		t.Fatalf("relays = %+v", feed.Relays)
	}
	if relay.SvID != 2 || relay.LastSeenS != 2 || relay.LastType != frame.L1STypeDCX || relay.TestMode {
		t.Errorf("relay = %+v", relay)
	}
	// The station messages were the last of SLAS, four seconds before now; the
	// report three and the DCX message two.
	if relay.SLASAgeS == nil || *relay.SLASAgeS != 4 || relay.DCReportAge == nil || *relay.DCReportAge != 3 || relay.DCXAge == nil || *relay.DCXAge != 2 {
		t.Errorf("relay ages = %v %v %v", relay.SLASAgeS, relay.DCReportAge, relay.DCXAge)
	}

	slas := feed.SLAS
	if slas == nil {
		t.Fatal("no SLAS set")
	}
	if slas.Satellite != "J02" || slas.IODP != 2 || slas.IODI == nil || *slas.IODI != 2 || slas.MaskAgeS != 10 {
		t.Errorf("set = %s iodp %d iodi %v, mask %d s old", slas.Satellite, slas.IODP, slas.IODI, slas.MaskAgeS)
	}
	if len(slas.Satellites) != len(l1sTestMaskNames) {
		t.Fatalf("%d satellites, want %d", len(slas.Satellites), len(l1sTestMaskNames))
	}
	issues := []int{86, 174, 49, 51, 46, 69, 220, 12, 58, 25, 39, 53, 53, 53}
	for i, name := range l1sTestMaskNames {
		sat, ok := slas.Satellites[name]
		if !ok || sat.Augmented == nil || !*sat.Augmented || sat.IOD == nil || *sat.IOD != issues[i] || sat.Unhealthy {
			t.Errorf("%s = %+v (present %v), want issue %d", name, sat, ok, issues[i])
		}
	}
	if j := slas.Satellites["J07"]; j.GnssID != 5 || j.SvID != 7 {
		t.Errorf("J07 = %+v", j)
	}

	if len(slas.Stations) != 13 {
		t.Fatalf("%d stations, want 13", len(slas.Stations))
	}
	sapporo := slas.Stations["0"]
	if sapporo.Code != 0 || sapporo.Name != "Sapporo" || sapporo.Lat == nil || *sapporo.Lat != 43.15 || *sapporo.Lon != 141.22 || *sapporo.HeightM != 50 {
		t.Errorf("Sapporo = %+v", sapporo)
	}
	if sapporo.Healthy == nil || !*sapporo.Healthy || sapporo.AgeS == nil || *sapporo.AgeS != 8 || sapporo.IODI == nil || *sapporo.IODI != 2 {
		t.Errorf("Sapporo's message = healthy %v, age %v, iodi %v", sapporo.Healthy, sapporo.AgeS, sapporo.IODI)
	}
	wantSapporo := map[string]float64{"G04": -2.96, "G08": -2.16, "G16": 2.56, "G18": -0.28, "G26": 1.8,
		"G27": 2.92, "G31": -1.2, "J02": 4.0, "J03": -5.28, "J07": 0.64}
	if !reflect.DeepEqual(sapporo.CorrectionsM, wantSapporo) || len(sapporo.Excluded) != 0 {
		t.Errorf("Sapporo's corrections = %v, excluded %v", sapporo.CorrectionsM, sapporo.Excluded)
	}
	wantTanegashima := map[string]float64{"G04": -0.12, "G08": 0.12, "G09": -2.24, "G16": 2.52, "G18": -6.28,
		"G26": 0.88, "G27": 3.76, "G31": -1.32, "J02": 4.48, "J03": -3.96, "J07": 2.12}
	if got := slas.Stations["9"]; got.Name != "Tanegashima" || !reflect.DeepEqual(got.CorrectionsM, wantTanegashima) {
		t.Errorf("Tanegashima = %+v", got)
	}
	// A station heard only in a station message has a place and no corrections.
	if kobe := slas.Stations["6"]; kobe.Name != "Kobe" || kobe.Lat == nil || kobe.Healthy != nil || kobe.CorrectionsM != nil {
		t.Errorf("Kobe = %+v", kobe)
	}

	if len(feed.Reports) != 1 {
		t.Fatalf("%d reports, want 1", len(feed.Reports))
	}
	report := feed.Reports[0]
	issued := time.Date(2026, 12, 11, 2, 35, 0, 0, time.UTC).Unix()
	if report.Classification != "regular" || report.ClassificationCode != 3 || report.Category != "marine" || report.CategoryCode != 14 ||
		report.InfoType != "issue" || report.Version != 1 || report.Issued == nil || *report.Issued != issued {
		t.Errorf("report = %+v", report)
	}
	at := l1sTestStart.Add(7 * time.Second).Unix()
	if report.FirstSeen != at || report.LastSeen != at || report.LastSeenS != 3 || !reflect.DeepEqual(report.Relays, []string{"J02"}) ||
		report.Data != "7d8b14600151f92a5e154bccaaf1c00000000000000000000004e0" {
		t.Errorf("report reception = %+v", report)
	}

	// The satellite's L1S signal is a row of its own, received and with no
	// health: L1S carries none of the satellite that sends it.
	row, ok := s.FeedSVs(now)["J02@1"]
	if !ok || row.GnssID != 5 || row.SvID != 2 || row.SigID != 1 || row.HealthCode != 0 {
		t.Errorf("J02@1 = %+v (present %v)", row, ok)
	}
	if caps := s.FeedStationCapabilities(now)["x20"]; len(caps) != 1 || caps[0].Gnss != 5 || caps[0].Sig != 1 || caps[0].Count != 9 {
		t.Errorf("capabilities = %+v", caps)
	}
}

// A message is used only inside the validity period of ICD Table 4.1.1-2.
func TestL1SMessagesAreServedOnlyWhileValid(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	health := l1sTestMessage(frame.L1STypeHealth, l1sTestField{17, 1, 1}) // GPS PRN 2
	l1sTestSend(s, "x20", 2, at, l1sTestMask, l1sTestIssue, l1sTestCorrection0, l1sTestStations0, health)

	slas := s.FeedL1S(at.Add(30 * time.Second)).SLAS
	if slas == nil || !slas.Satellites["G02"].Unhealthy || slas.Satellites["G04"].Unhealthy {
		t.Fatalf("health at 26 s: %+v", slas)
	}
	// The health message is good for 30 seconds.
	slas = s.FeedL1S(at.Add(35 * time.Second)).SLAS
	if slas == nil || slas.Satellites["G02"].Unhealthy || slas.Satellites["G02"].IOD == nil || slas.Stations["0"].CorrectionsM == nil {
		t.Fatalf("at 35 s: %+v", slas)
	}
	// The mask is good for 60 seconds, and nothing is read without it.
	if feed := s.FeedL1S(at.Add(61 * time.Second)); feed == nil || feed.SLAS != nil {
		t.Fatalf("at 61 s the set is still served: %+v", feed.SLAS)
	}
	// A new mask alone: the issue and correction messages are past their own minute.
	s.Apply(l1sTestFrame("x20", 2, at.Add(70*time.Second), l1sTestMask))
	slas = s.FeedL1S(at.Add(71 * time.Second)).SLAS
	if slas == nil || slas.IODI != nil || slas.Satellites["G02"].IOD != nil || slas.Satellites["G02"].Augmented != nil {
		t.Fatalf("issue numbers outlived their message: %+v", slas)
	}
	sapporo := slas.Stations["0"]
	if sapporo.Lat == nil || sapporo.Healthy != nil || sapporo.CorrectionsM != nil || sapporo.AgeS != nil {
		t.Errorf("Sapporo after its corrections expired = %+v", sapporo)
	}
}

// The issue and correction messages name satellites only through the mask
// with their IODP. One that names another mask, or a satellite the mask does
// not have, is not read against it.
func TestL1SMessagesMustBelongToTheMask(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	otherIssue := l1sTestEdit(l1sTestIssue, l1sTestField{223, 2, 3})
	otherCorrection := l1sTestEdit(l1sTestCorrection0, l1sTestField{14, 2, 3})
	l1sTestSend(s, "x20", 2, at, l1sTestMask, otherIssue, otherCorrection)
	slas := s.FeedL1S(at.Add(5 * time.Second)).SLAS
	if slas == nil || slas.IODI != nil || slas.Satellites["G02"].IOD != nil {
		t.Fatalf("an issue message of another mask was read: %+v", slas)
	}
	if _, ok := slas.Stations["0"]; ok {
		t.Errorf("corrections of another mask were read: %+v", slas.Stations["0"])
	}

	// The mask has fourteen satellites; a fifteenth selection bit names none of them.
	s = New(4)
	beyondIssue := l1sTestEdit(l1sTestIssue, l1sTestField{16 + 14, 1, 1})
	beyondCorrection := l1sTestEdit(l1sTestCorrection0, l1sTestField{25 + 14, 1, 1})
	l1sTestSend(s, "x20", 2, at, l1sTestMask, beyondIssue, beyondCorrection)
	slas = s.FeedL1S(at.Add(5 * time.Second)).SLAS
	if slas == nil || slas.Satellites["G02"].IOD != nil || len(slas.Stations) != 0 {
		t.Errorf("messages selecting a satellite outside the mask were read: %+v", slas)
	}
}

// With the second satellite deselected, the second issue number and the second
// correction belong to the third satellite.
func TestL1SValuesFollowTheSelectedSatellites(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	issue := l1sTestMessage(frame.L1STypeIssue, l1sTestField{14, 2, 1},
		l1sTestField{16, 3, 0b101}, l1sTestField{39, 8, 11}, l1sTestField{47, 8, 22}, l1sTestField{223, 2, 2})
	correction := l1sTestMessage(frame.L1STypeCorrection, l1sTestField{14, 2, 2}, l1sTestField{16, 2, 1}, l1sTestField{18, 6, 5},
		l1sTestField{25, 3, 0b101}, l1sTestField{48, 12, 25}, l1sTestField{60, 12, 0xFE7}) // +1.00 m and -1.00 m
	l1sTestSend(s, "x20", 2, at, l1sTestMask, issue, correction)
	slas := s.FeedL1S(at.Add(3 * time.Second)).SLAS
	if slas == nil {
		t.Fatal("no set")
	}
	g02, g04, g07 := slas.Satellites["G02"], slas.Satellites["G04"], slas.Satellites["G07"]
	if g02.IOD == nil || *g02.IOD != 11 || g04.IOD != nil || g04.Augmented == nil || *g04.Augmented || g07.IOD == nil || *g07.IOD != 22 {
		t.Errorf("issue numbers: G02 %+v, G04 %+v, G07 %+v", g02, g04, g07)
	}
	if got, want := slas.Stations["5"].CorrectionsM, map[string]float64{"G02": 1, "G07": -1}; !reflect.DeepEqual(got, want) {
		t.Errorf("Komatsu's corrections = %v, want %v", got, want)
	}
	if got := slas.Stations["5"]; got.Name != "Komatsu" || got.IODI == nil || *got.IODI != 1 {
		t.Errorf("Komatsu = %+v", got)
	}
}

func TestL1SUnhealthyStationAndExcludedSatellite(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	// Station 3 flags itself unhealthy: none of its corrections may be used.
	unhealthy := l1sTestEdit(l1sTestCorrection0, l1sTestField{18, 6, 3}, l1sTestField{24, 1, 1})
	// Station 0 sends its second correction (G08) as -81.92 m: do not use.
	excluding := l1sTestEdit(l1sTestCorrection0, l1sTestField{60, 12, 0x800})
	l1sTestSend(s, "x20", 2, at, l1sTestMask, unhealthy, excluding)
	slas := s.FeedL1S(at.Add(3 * time.Second)).SLAS
	if slas == nil {
		t.Fatal("no set")
	}
	hitachiota := slas.Stations["3"]
	if hitachiota.Name != "Hitachiota" || hitachiota.Healthy == nil || *hitachiota.Healthy || hitachiota.CorrectionsM != nil || hitachiota.Excluded != nil {
		t.Errorf("unhealthy station = %+v", hitachiota)
	}
	sapporo := slas.Stations["0"]
	if _, listed := sapporo.CorrectionsM["G08"]; listed || !reflect.DeepEqual(sapporo.Excluded, []string{"G08"}) || len(sapporo.CorrectionsM) != 9 {
		t.Errorf("excluded satellite: corrections %v, excluded %v", sapporo.CorrectionsM, sapporo.Excluded)
	}
}

// A type 0 puts the satellite's L1S in test mode: what it sent before is
// discarded and what it sends in the next minute is not used.
func TestL1STestModeSetsASatelliteAside(t *testing.T) {
	s := New(4)
	at := l1sTestSend(s, "x20", 2, l1sTestStart, l1sTestAll()...)
	if feed := s.FeedL1S(at); feed.SLAS == nil || len(feed.Reports) != 1 {
		t.Fatalf("before the test message: %+v", feed)
	}
	test := at.Add(time.Second)
	s.Apply(l1sTestFrame("x20", 2, test, l1sTestMessage(frame.L1STypeTest)))
	feed := s.FeedL1S(test)
	if feed.SLAS != nil || !feed.Relays["J02"].TestMode || feed.Relays["J02"].LastType != frame.L1STypeTest {
		t.Fatalf("after the test message: set %+v, relay %+v", feed.SLAS, feed.Relays["J02"])
	}
	// A report it relayed before is the report's own, relayed by any satellite: it stays.
	if len(feed.Reports) != 1 {
		t.Errorf("reports after the test message = %d", len(feed.Reports))
	}

	// Inside the minute nothing is taken: no set, and no new report.
	other := l1sTestEdit(l1sTestReport, l1sTestField{17, 4, 10}) // a weather report
	l1sTestSend(s, "x20", 2, test.Add(10*time.Second), l1sTestMask, l1sTestIssue, other)
	feed = s.FeedL1S(test.Add(15 * time.Second))
	if feed.SLAS != nil || len(feed.Reports) != 1 || !feed.Relays["J02"].TestMode {
		t.Fatalf("in the hold: set %+v, %d reports", feed.SLAS, len(feed.Reports))
	}
	// After it the satellite is used again.
	l1sTestSend(s, "x20", 2, test.Add(61*time.Second), l1sTestMask, other)
	feed = s.FeedL1S(test.Add(63 * time.Second))
	if feed.SLAS == nil || len(feed.Reports) != 2 || feed.Relays["J02"].TestMode {
		t.Fatalf("after the hold: set %+v, %d reports, relay %+v", feed.SLAS, len(feed.Reports), feed.Relays["J02"])
	}
}

// A replayed type 0 discards the messages its satellite sent before it and in
// its minute, and leaves the later ones.
func TestL1SLateTestMessageDiscardsOnlyItsOwnTime(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	s.Apply(l1sTestFrame("x20", 2, at, l1sTestStations0))                     // before the type 0
	s.Apply(l1sTestFrame("x20", 2, at.Add(90*time.Second), l1sTestStations7)) // after its minute
	s.Apply(l1sTestFrame("x20", 2, at.Add(95*time.Second), l1sTestMask))
	s.Apply(l1sTestFrame("x20", 2, at.Add(10*time.Second), l1sTestMessage(frame.L1STypeTest))) // delivered late
	slas := s.FeedL1S(at.Add(100 * time.Second)).SLAS
	if slas == nil {
		t.Fatal("the mask sent after the test minute was discarded")
	}
	if _, kept := slas.Stations["0"]; kept {
		t.Error("a station message from before the type 0 survived it")
	}
	if _, kept := slas.Stations["7"]; !kept {
		t.Error("a station message from after the test minute was discarded")
	}
}

// A receiver takes its messages from one satellite, so the set served is one
// satellite's: the one with the newest mask.
func TestL1SSetComesFromOneSatellite(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	l1sTestSend(s, "x20", 2, at, l1sTestMask, l1sTestIssue)
	// J03 sends another mask, a moment later, and the Sapporo corrections.
	otherMask := l1sTestEdit(l1sTestMask, l1sTestField{14, 2, 3}, l1sTestField{16, 1, 1}) // IODP 3, with G01
	otherCorrection := l1sTestEdit(l1sTestCorrection0, l1sTestField{14, 2, 3})
	l1sTestSend(s, "x20", 3, at.Add(5*time.Second), otherMask, otherCorrection)

	slas := s.FeedL1S(at.Add(8 * time.Second)).SLAS
	if slas == nil || slas.Satellite != "J03" || slas.IODP != 3 || len(slas.Satellites) != 15 {
		t.Fatalf("set = %+v", slas)
	}
	// J02's issue message is not read against J03's mask, whatever its IODP.
	if _, ok := slas.Satellites["G01"]; !ok || slas.IODI != nil || slas.Satellites["G02"].IOD != nil {
		t.Errorf("another satellite's issue message was used: %+v", slas)
	}
	if slas.Stations["0"].CorrectionsM == nil {
		t.Errorf("J03's own corrections are missing: %+v", slas.Stations)
	}
	// When J03 falls silent its mask ages out and J02's set, kept apart, is served.
	l1sTestSend(s, "x20", 2, at.Add(62*time.Second), l1sTestMask, l1sTestIssue)
	slas = s.FeedL1S(at.Add(70 * time.Second)).SLAS
	if slas == nil || slas.Satellite != "J02" || slas.IODP != 2 || slas.Satellites["G02"].IOD == nil || len(slas.Stations) != 0 {
		t.Fatalf("set after J03 aged out = %+v", slas)
	}
}

// A report is sent again and again, by every satellite that relays it, with a
// count in its reserved bits. It is one report.
func TestL1SReportsAreKeptOnce(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	for i := 0; i < 16; i++ {
		repeat := l1sTestEdit(l1sTestReport, l1sTestField{220, 6, uint64(i)})
		s.Apply(l1sTestFrame("x20", 2+i%2, at.Add(time.Duration(4*i)*time.Second), repeat))
	}
	weather := l1sTestEdit(l1sTestReport, l1sTestField{14, 3, 2}, l1sTestField{17, 4, 10}, l1sTestField{41, 2, 2}) // priority, weather, cancellation
	s.Apply(l1sTestFrame("x20", 2, at.Add(30*time.Second), weather))
	now := at.Add(70 * time.Second)
	feed := s.FeedL1S(now)
	if len(feed.Reports) != 2 {
		t.Fatalf("%d reports, want 2", len(feed.Reports))
	}
	// The most recently relayed first.
	marine, other := feed.Reports[0], feed.Reports[1]
	if marine.Category != "marine" || marine.FirstSeen != at.Unix() || marine.LastSeen != at.Add(60*time.Second).Unix() ||
		marine.LastSeenS != 10 || !reflect.DeepEqual(marine.Relays, []string{"J02", "J03"}) {
		t.Errorf("marine report = %+v", marine)
	}
	// Its data field is the newest transmission's, count and all.
	if marine.Data != "7d8b14600151f92a5e154bccaaf1c00000000000000000000004f0" {
		t.Errorf("marine data = %s", marine.Data)
	}
	if other.Category != "weather" || other.Classification != "priority" || other.InfoType != "cancellation" || !reflect.DeepEqual(other.Relays, []string{"J02"}) {
		t.Errorf("weather report = %+v", other)
	}

	// A day after it was last relayed a report is gone, and so is the feed.
	s.ExpireStations(at.Add(25 * time.Hour))
	if feed := s.FeedL1S(at.Add(25 * time.Hour)); feed != nil {
		t.Errorf("feed a day later = %+v", feed)
	}
}

func TestL1SReportsAreBounded(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	for i := 0; i < l1sReportLimit+40; i++ {
		report := l1sTestEdit(l1sTestReport, l1sTestField{60, 16, uint64(i)})
		s.Apply(l1sTestFrame("x20", 2, at.Add(time.Duration(i)*time.Second), report))
	}
	s.l1sMu.Lock()
	held := len(s.l1s.reports)
	s.l1sMu.Unlock()
	if held != l1sReportLimit {
		t.Errorf("%d reports held, want the limit of %d", held, l1sReportLimit)
	}
	feed := s.FeedL1S(at.Add(time.Duration(l1sReportLimit+40) * time.Second))
	if len(feed.Reports) != l1sReportFeedLimit {
		t.Fatalf("%d reports served, want %d", len(feed.Reports), l1sReportFeedLimit)
	}
	// The newest are kept and served, newest first.
	if got, want := feed.Reports[0].LastSeen, at.Add(time.Duration(l1sReportLimit+39)*time.Second).Unix(); got != want {
		t.Errorf("first report last seen %d, want %d", got, want)
	}
}

func TestL1SIssuedYear(t *testing.T) {
	header := func(month, day, hour, minute int) frame.QZSSDCReport {
		return frame.QZSSDCReport{Month: month, Day: day, Hour: hour, Minute: minute}
	}
	for _, tc := range []struct {
		name     string
		header   frame.QZSSDCReport
		received time.Time
		want     time.Time
	}{
		{"same day", header(12, 11, 2, 35), time.Date(2026, 12, 11, 5, 43, 0, 0, time.UTC), time.Date(2026, 12, 11, 2, 35, 0, 0, time.UTC)},
		{"issued before the new year", header(12, 31, 23, 50), time.Date(2027, 1, 1, 0, 5, 0, 0, time.UTC), time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC)},
		{"a receiver clock just behind the new year", header(1, 1, 0, 2), time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 2, 0, 0, time.UTC)},
		{"leap day", header(2, 29, 12, 0), time.Date(2028, 2, 29, 13, 0, 0, 0, time.UTC), time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC)},
	} {
		got, ok := l1sIssued(tc.header, tc.received)
		if !ok || !got.Equal(tc.want) {
			t.Errorf("%s: issued %v (ok %v), want %v", tc.name, got, ok, tc.want)
		}
	}
	for _, bad := range []frame.QZSSDCReport{header(0, 11, 2, 35), header(13, 1, 0, 0), header(4, 31, 0, 0), header(12, 11, 24, 0), header(12, 11, 2, 60), header(2, 30, 0, 0)} {
		if got, ok := l1sIssued(bad, time.Date(2026, 12, 11, 5, 43, 0, 0, time.UTC)); ok {
			t.Errorf("%+v resolved to %v", bad, got)
		}
	}
	// A report whose fields are no date is served without a time of issue.
	s := New(4)
	s.Apply(l1sTestFrame("x20", 2, l1sTestStart, l1sTestEdit(l1sTestReport, l1sTestField{21, 4, 0})))
	if feed := s.FeedL1S(l1sTestStart); len(feed.Reports) != 1 || feed.Reports[0].Issued != nil {
		t.Errorf("report with month 0 = %+v", feed.Reports)
	}
}

// A station that reconnects delivers what it held in its spool. Those messages
// are as old as when it received them.
func TestL1SMessagesKeepTheAgeOfTheirReception(t *testing.T) {
	s := New(4)
	now := l1sTestStart
	replayed := func(age time.Duration, words []uint32) *ingest.RawFrame {
		f := l1sTestFrame("x20", 2, now.Add(-age), words)
		f.RecvLocal, f.RecvStamped = now, true
		return f
	}
	s.Apply(replayed(10*time.Minute, l1sTestMask))
	s.Apply(replayed(10*time.Minute, l1sTestReport))
	feed := s.FeedL1S(now)
	if feed == nil || feed.LastMessageS != 600 || len(feed.Relays) != 0 || feed.SLAS != nil {
		t.Fatalf("after a replay: %+v", feed)
	}
	if len(feed.Reports) != 1 || feed.Reports[0].LastSeenS != 600 {
		t.Errorf("replayed report = %+v", feed.Reports)
	}

	// A pushed frame its station did not stamp has no reception time: it is
	// counted and shows the signal, and nothing is taken from it.
	s = New(4)
	unstamped := l1sTestFrame("x20", 2, now, l1sTestMask)
	unstamped.RecvLocal = now
	s.Apply(unstamped)
	if feed := s.FeedL1S(now); feed != nil {
		t.Errorf("an unstamped frame made a feed: %+v", feed)
	}
	if caps := s.FeedStationCapabilities(now)["x20"]; len(caps) != 1 || caps[0].Sig != 1 {
		t.Errorf("capabilities = %+v", caps)
	}
}

func TestL1SMetrics(t *testing.T) {
	s := New(4)
	count := func(label string) float64 { return testutil.ToFloat64(metrics.L1SMessagesTotal.WithLabelValues(label)) }
	labels := []string{"mask", "issue", "correction", "stations", "dc_report", "dcx", "test", "health", "null", "other"}
	before := map[string]float64{}
	for _, label := range labels {
		before[label] = count(label)
	}
	decoded := testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("5", "l1s"))
	at := l1sTestSend(s, "x20", 2, l1sTestStart, l1sTestAll()...)
	at = l1sTestSend(s, "x20", 2, at.Add(time.Second), l1sTestMessage(frame.L1STypeHealth), l1sTestMessage(frame.L1STypeNull), l1sTestMessage(45))
	want := map[string]float64{"mask": 1, "issue": 1, "correction": 2, "stations": 3, "dc_report": 1, "dcx": 1, "test": 0, "health": 1, "null": 1, "other": 1}
	for _, label := range labels {
		if got := count(label) - before[label]; got != want[label] {
			t.Errorf("%s messages counted = %v, want %v", label, got, want[label])
		}
	}
	if got := testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("5", "l1s")) - decoded; got != 12 {
		t.Errorf("decoded frames = %v, want 12", got)
	}

	s.ExpireStations(at)
	if got := testutil.ToFloat64(metrics.L1SRelays.WithLabelValues("normal")); got != 1 {
		t.Errorf("relaying satellites = %v", got)
	}
	if got := testutil.ToFloat64(metrics.L1SRelays.WithLabelValues("test")); got != 0 {
		t.Errorf("satellites in test mode = %v", got)
	}
	if got := testutil.ToFloat64(metrics.L1SReports.WithLabelValues("regular")); got != 1 {
		t.Errorf("regular reports = %v", got)
	}
	if got := testutil.ToFloat64(metrics.L1SReports.WithLabelValues("maximum_priority")); got != 0 {
		t.Errorf("maximum priority reports = %v", got)
	}
	if gps, qzss := testutil.ToFloat64(metrics.L1SSLASSatellites.WithLabelValues("gps")), testutil.ToFloat64(metrics.L1SSLASSatellites.WithLabelValues("qzss")); gps != 11 || qzss != 3 {
		t.Errorf("mask satellites = %v GPS, %v QZSS", gps, qzss)
	}

	// A satellite in test mode, and five minutes on with nothing heard.
	s.Apply(l1sTestFrame("x20", 2, at.Add(time.Second), l1sTestMessage(frame.L1STypeTest)))
	s.ExpireStations(at.Add(2 * time.Second))
	if normal, test := testutil.ToFloat64(metrics.L1SRelays.WithLabelValues("normal")), testutil.ToFloat64(metrics.L1SRelays.WithLabelValues("test")); normal != 0 || test != 1 {
		t.Errorf("in test mode: normal %v, test %v", normal, test)
	}
	if got := testutil.ToFloat64(metrics.L1SSLASSatellites.WithLabelValues("gps")); got != 0 {
		t.Errorf("mask satellites in test mode = %v", got)
	}
	s.ExpireStations(at.Add(6 * time.Minute))
	if normal, test, reports := testutil.ToFloat64(metrics.L1SRelays.WithLabelValues("normal")), testutil.ToFloat64(metrics.L1SRelays.WithLabelValues("test")),
		testutil.ToFloat64(metrics.L1SReports.WithLabelValues("regular")); normal != 0 || test != 0 || reports != 0 {
		t.Errorf("six minutes on: normal %v, test %v, reports %v", normal, test, reports)
	}
}

func TestL1SRejectedFramesAreCounted(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	crc := metrics.NavCRCFailTotal.WithLabelValues("5", "1", "x20")
	malformed := metrics.DecodeErrorsTotal.WithLabelValues("5", "l1s")
	crcBefore, malformedBefore := testutil.ToFloat64(crc), testutil.ToFloat64(malformed)

	flipped := append([]uint32(nil), l1sTestMask...)
	flipped[3] ^= 1 << 7
	s.Apply(l1sTestFrame("x20", 2, at, flipped))
	s.Apply(l1sTestFrame("x20", 2, at, l1sTestEdit(l1sTestMask, l1sTestField{0, 8, 0x8B}))) // no L1S preamble
	if got := testutil.ToFloat64(crc) - crcBefore; got != 2 {
		t.Errorf("check failures counted = %v, want 2", got)
	}
	s.Apply(l1sTestFrame("x20", 2, at, l1sTestMask[:7]))
	s.Apply(l1sTestFrame("x20", 2, at, l1sTestMessage(frame.L1STypeMask, l1sTestField{16, 24, 0xFFFFFF}))) // 24 satellites
	if got := testutil.ToFloat64(malformed) - malformedBefore; got != 2 {
		t.Errorf("malformed messages counted = %v, want 2", got)
	}
	if feed := s.FeedL1S(at); feed != nil {
		t.Errorf("rejected frames made a feed: %+v", feed)
	}
	if rows := s.FeedSVs(at); len(rows) != 0 {
		t.Errorf("rejected frames made rows: %v", rows)
	}
}

func TestL1SProjectionAndReset(t *testing.T) {
	s := NewProjection(4)
	masks := testutil.ToFloat64(metrics.L1SMessagesTotal.WithLabelValues("mask"))
	decoded := testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("5", "l1s"))
	at := l1sTestSend(s, "x20", 2, l1sTestStart, l1sTestAll()...)
	s.ExpireStations(at)
	if testutil.ToFloat64(metrics.L1SMessagesTotal.WithLabelValues("mask")) != masks || testutil.ToFloat64(metrics.DecodeTotal.WithLabelValues("5", "l1s")) != decoded {
		t.Fatal("a projection reported L1S metrics")
	}
	if feed := s.FeedL1S(at); feed == nil || feed.SLAS == nil || len(feed.Reports) != 1 {
		t.Fatalf("projection feed = %+v", feed)
	}
	s.Reset()
	if feed := s.FeedL1S(at); feed != nil {
		t.Fatalf("feed after reset = %+v", feed)
	}
}

// Stations deliver messages while the feeds are read, entries expire and an
// audience is reset: the race detector checks the service's own lock.
func TestL1SConcurrentUse(t *testing.T) {
	s := New(4)
	var wg sync.WaitGroup
	for i, source := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			at := l1sTestStart
			for round := 0; round < 30; round++ {
				at = l1sTestSend(s, source, 2+i, at.Add(time.Second), l1sTestAll()...)
				s.Apply(l1sTestFrame(source, 2+i, at, l1sTestMessage(frame.L1STypeTest)))
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			at := l1sTestStart.Add(time.Duration(i) * time.Second)
			s.FeedL1S(at)
			s.FeedSVs(at)
			s.ExpireStations(at)
			if i%50 == 49 {
				s.Reset()
			}
		}
	}()
	wg.Wait()
}

// The reports are passed on under the terms of IS-QZSS-DCR, which must be
// shown with them: every feed carries both texts, word for word.
func TestDCReportTermsAreVerbatim(t *testing.T) {
	s := New(4)
	s.Apply(l1sTestFrame("x20", 2, l1sTestStart, l1sTestReport))
	terms := s.FeedL1S(l1sTestStart).ReportTerms
	if terms == nil || len(terms.DisclaimerOfLiability) != 4 || len(terms.AdditionalTermsOfUse) != 2 || !strings.HasPrefix(terms.Source, "IS-QZSS-DCR-017") {
		t.Fatalf("report terms = %+v", terms)
	}
	sum := sha256.Sum256([]byte(strings.Join(append(append([]string(nil), terms.DisclaimerOfLiability...), terms.AdditionalTermsOfUse...), " ")))
	if got := hex.EncodeToString(sum[:]); got != "15952e3bd4e698de4629558a545abc7381b86419bdabd94395aa1ab1a60d7a8c" {
		t.Errorf("the terms differ from the ICD's text: digest %s", got)
	}
	for i, want := range []string{"The Cabinet Office, Government of Japan", "(1) With respect to this Document", "(2) With respect to satellite positioning services", "(3) To the extent permitted by applicable laws"} {
		if !strings.HasPrefix(terms.DisclaimerOfLiability[i], want) {
			t.Errorf("disclaimer paragraph %d starts %q", i, terms.DisclaimerOfLiability[i][:40])
		}
	}
	if !strings.Contains(terms.AdditionalTermsOfUse[1], "You shall display the contents of the Disclaimer of Liability to such users") ||
		!strings.Contains(terms.AdditionalTermsOfUse[1], "You shall display this Additional Terms of Use to such users") {
		t.Errorf("additional terms = %q", terms.AdditionalTermsOfUse)
	}
	// A consumer that alters its copy does not alter the next feed's.
	terms.DisclaimerOfLiability[0], terms.AdditionalTermsOfUse[0] = "", ""
	if again := s.FeedL1S(l1sTestStart).ReportTerms; again.DisclaimerOfLiability[0] == "" || again.AdditionalTermsOfUse[0] == "" {
		t.Error("the feed shares its terms with its consumers")
	}
}

func TestL1SDCXReceptionAndContent(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	alert := []uint32{0x53b0604d, 0xe19524cd, 0xa305b2c1, 0xe355b578, 0x00000ccc, 0x00000000, 0x00000010, 0x22a81880}
	repeat := l1sTestEdit(alert, l1sTestField{14, 10, 513}, l1sTestField{220, 6, 63})
	update := l1sTestEdit(alert, l1sTestField{24, 2, 2})
	clear := l1sTestEdit(alert, l1sTestField{24, 2, 3})
	s.Apply(l1sTestFrame("one", 2, at.Add(42*time.Second), repeat))
	s.Apply(l1sTestFrame("two", 3, at, alert)) // later delivery of an earlier observation
	s.Apply(l1sTestFrame("one", 2, at.Add(43*time.Second), update))
	s.Apply(l1sTestFrame("one", 2, at.Add(44*time.Second), clear))
	s.Apply(l1sTestFrame("two", 3, at.Add(45*time.Second), l1sTestDCX))
	s.Apply(l1sTestFrame("one", 2, at.Add(45*time.Second), l1sTestReport))
	now := at.Add(time.Minute)
	f := s.FeedL1S(now)
	if len(f.DCX) != 3 || f.DCX[0].MessageType != "all_clear" || f.DCX[1].MessageType != "update" || f.DCX[2].MessageType != "alert" || len(f.Reports) != 1 || len(f.Reports[0].Body.Areas) != 4 {
		t.Fatalf("reports = %+v, DCX = %+v", f.Reports, f.DCX)
	}
	got := f.DCX[2]
	wire, err := frame.DecodeQZSSL1S(repeat)
	if err != nil {
		t.Fatal(err)
	}
	if got.FirstSeen != at.Unix() || got.LastSeen != at.Unix()+42 || got.LastSeenS != 18 || !reflect.DeepEqual(got.Relays, []string{"J02", "J03"}) || got.Data != hex.EncodeToString(wire.Data[:]) {
		t.Fatalf("reception = %+v", got.ReportReception)
	}
	j2, j3 := f.Relays["J02"], f.Relays["J03"]
	if j2.DCXNull == nil || *j2.DCXNull || j3.DCXNull == nil || !*j3.DCXNull || j3.DCXDesignation.Mask != 96 || f.DCXSource == "" {
		t.Fatalf("relays = %+v, source = %q", f.Relays, f.DCXSource)
	}
	got.Extension.Areas[0].Name = ""
	*j3.DCXNull = false
	f.Reports[0].Body.Areas[0].Warning.Name = ""
	next := s.FeedL1S(now)
	if next.DCX[2].Extension.Areas[0].Name == "" || !*next.Relays["J03"].DCXNull || next.Reports[0].Body.Areas[0].Warning.Name == "" {
		t.Fatal("editing a returned snapshot changed the store")
	}
	later := now.Add(25 * time.Hour)
	s.Apply(l1sTestFrame("one", 2, later, l1sTestDCX))
	if f := s.FeedL1S(later); f == nil || len(f.DCX) != 0 || len(f.Reports) != 0 {
		t.Fatalf("expired reports = %+v", f)
	}
}

func TestL1SDCXRetentionAndTestHold(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	for i := 0; i < l1sReportLimit+2; i++ {
		s.Apply(l1sTestFrame("one", 2, at.Add(time.Duration(i)*time.Second), l1sTestMessage(44, l1sTestField{24, 2, 1}, l1sTestField{50, 14, uint64(i + 1)})))
	}
	s.Apply(l1sTestFrame("one", 2, at.Add(-time.Minute), l1sTestMessage(44, l1sTestField{24, 2, 3})))
	now := at.Add(time.Duration(l1sReportLimit+3) * time.Second)
	s.Apply(l1sTestFrame("one", 2, now, l1sTestReport))
	s.Apply(l1sTestFrame("one", 3, now, l1sTestMessage(0)))
	s.Apply(l1sTestFrame("one", 3, now.Add(time.Second), l1sTestMessage(44, l1sTestField{24, 2, 3})))
	f := s.FeedL1S(now.Add(2 * time.Second))
	if len(s.l1s.dcx) != l1sReportLimit || len(f.DCX) != l1sReportFeedLimit || len(f.Reports) != 1 || f.DCX[0].OnsetCode != l1sReportLimit+2 || f.Relays["J03"].DCXDesignation != nil {
		t.Fatalf("held %d, served %d and %d DCR, relay %+v", len(s.l1s.dcx), len(f.DCX), len(f.Reports), f.Relays["J03"])
	}
	for _, r := range s.l1s.dcx {
		if r.last.Before(at.Add(2 * time.Second)) {
			t.Fatal("a stale replay displaced a newer report")
		}
	}
}

func TestL1SNankaiHeadlineReassembly(t *testing.T) {
	s := New(4)
	at := l1sTestStart
	page := func(n int, data []byte) []uint32 {
		fields := []l1sTestField{{17, 4, 4}, {21, 4, 12}, {25, 5, 11}, {53, 4, 2}, {201, 6, uint64(n)}, {207, 6, 2}, {214, 6, 1}}
		for i, b := range data {
			fields = append(fields, l1sTestField{57 + 8*i, 8, uint64(b)})
		}
		return l1sTestMessage(43, fields...)
	}
	// Split a three-byte character across pages; each part alone is invalid UTF-8.
	second := page(2, []byte{0x9c, 0xb0})
	first := page(1, []byte("12345678901234567\xe5"))
	s.Apply(l1sTestFrame("x20", 2, at, second))
	if got := s.FeedL1S(at).Reports[0]; got.Headline != "" || got.Body.Page.Text != "" {
		t.Fatalf("partial = %+v", got)
	}
	s.Apply(l1sTestFrame("x20", 2, at.Add(time.Second), first))
	if got := s.FeedL1S(at.Add(time.Second)).Reports[0]; got.Headline != "12345678901234567地" {
		t.Fatalf("complete headline = %q", got.Headline)
	}
	diff := page(2, []byte("another ending"))
	// A different information serial is a separate report.
	s.Apply(l1sTestFrame("x20", 2, at, l1sTestEdit(diff, l1sTestField{53, 4, 4})))
	if got := s.FeedL1S(at.Add(time.Second)).Reports[0].Headline; got == "" {
		t.Fatal("unrelated report invalidated the headline")
	}
	s.Apply(l1sTestFrame("x20", 2, at, diff))
	for _, report := range s.FeedL1S(at.Add(time.Second)).Reports {
		if report.Headline != "" {
			t.Fatal("assembled a headline from conflicting page contents")
		}
	}
}
