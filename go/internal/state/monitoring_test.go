package state

import (
	"encoding/binary"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/glonass"
	"github.com/ptudor/gnss/kepler"
	"github.com/ptudor/navlistener/internal/ingest"
)

func TestMonitoringWitnessesExpiryAndReset(t *testing.T) {
	s := New(2)
	now := time.Now()
	for _, sig := range []int{0, 3} {
		key := Key{G: gnss.Galileo, Sv: 14, Sig: sig}
		seen := map[string]time.Time{"same-station": now, "expired": now.Add(-61 * time.Second), "future": now.Add(time.Minute)}
		if sig == 3 {
			seen["another-station"] = now.Add(-time.Second)
		}
		s.shardFor(key).m[key] = &svState{key: key, lastSeen: now, seenBy: seen, havePos: true, pos: gnss.ECEF{X: 29600000}, posAt: now,
			haveEph: true, eph: kepler.Ephemeris{Toe: towFor(key.G, now)}, ephAt: now, haveWN: true, posOrbitAt: now}
	}
	got := s.MonitoringSatellites(now)
	if len(got) != 1 || len(got[0].WitnessTimes) != 2 || got[0].Position == nil {
		t.Fatalf("bad distinct witness count: %+v", got)
	}
	got = s.MonitoringSatellites(now.Add(10 * time.Minute))
	if len(got) != 1 || len(got[0].WitnessTimes) != 0 || got[0].Position != nil {
		t.Fatal("stale evidence or vanished satellite")
	}
	s.Expire(now.Add(24*time.Hour), time.Hour)
	got = s.MonitoringSatellites(now.Add(24 * time.Hour))
	if len(got) != 1 || got[0].Name != "E14" || got[0].Position != nil {
		t.Fatal("expiry lost expected identity")
	}
	s.Reset()
	if len(s.MonitoringSatellites(now)) != 0 {
		t.Fatal("withdrawn identity survived audience reset")
	}
}

func TestMonitoringReplayCannotRefreshOrRewindWitness(t *testing.T) {
	s := New(1)
	now := time.Now()
	apply := func(stamp, arrival time.Time, stamped bool) {
		s.Apply(&ingest.RawFrame{Source: "station", Recv: stamp, RecvLocal: arrival, RecvStamped: stamped,
			GnssID: gnss.GPS, SvID: 5, Words: sf1Words(85)})
	}
	apply(now.Add(-12*time.Hour), now, true)
	if len(s.MonitoringSatellites(now)[0].WitnessTimes) != 0 {
		t.Fatal("historical observation became current on arrival")
	}
	apply(now, now, true)
	apply(now.Add(-12*time.Hour), now.Add(time.Second), true)
	got := s.MonitoringSatellites(now.Add(time.Second))[0].WitnessTimes
	if len(got) != 1 || got[0] != now.Unix() {
		t.Fatalf("old replay rewound newer evidence: %v", got)
	}
	apply(now, now.Add(61*time.Second), true)
	apply(now.Add(61*time.Second), now.Add(61*time.Second), false)
	if len(s.MonitoringSatellites(now.Add(61 * time.Second))[0].WitnessTimes) != 0 {
		t.Fatal("retry or unstamped receipt renewed an expired witness")
	}
}

// Synthetic SBF blocks with independent broadcast and transport CRCs. The L1
// page is subframe 1 of the synthetic G05 data set the word-frame tests use,
// in the GPSRawCA layout, so it passes the collector's own LNAV check.
var sbfGPSL1 = sbfNavigationPage(4017, 5, 0, sf1Words(85))

const sbfGPSL5MT12 = "2440078eb30f3c0000000000000005010004000000c0148b00000000000000000000000000000000000000000000000000000000c30a0000000060d7"

// sbfNavigationPage frames NAVBits words as a navigation page block that the
// receiver marked as verified, and returns the block in hex.
func sbfNavigationPage(block uint16, svid, source byte, words []uint32) string {
	body := make([]byte, 12+4*len(words))
	body[6], body[7], body[9] = svid, 1, source
	for i, w := range words {
		binary.LittleEndian.PutUint32(body[12+4*i:], w)
	}
	return hex.EncodeToString(sbfBlock(block, body))
}

// sbfBlock frames a body as an SBF block: sync, CRC-16-CCITT over the ID,
// length and body, then those fields.
func sbfBlock(id uint16, body []byte) []byte {
	block := make([]byte, 8, 8+len(body))
	block[0], block[1] = '$', '@'
	binary.LittleEndian.PutUint16(block[4:], id)
	binary.LittleEndian.PutUint16(block[6:], uint16(8+len(body)))
	block = append(block, body...)
	var crc uint16
	for _, b := range block[4:] {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint16(block[2:], crc)
	return block
}

func gpsSBFFrame(t *testing.T, wire, source string, observed, arrival time.Time) *ingest.RawFrame {
	t.Helper()
	block, err := hex.DecodeString(wire)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ingest.RestoreSBF(int(binary.LittleEndian.Uint16(block[4:6])), block[8:], block[:8])
	if err != nil {
		t.Fatal(err)
	}
	f.Source, f.Recv, f.RecvLocal, f.RecvStamped = source, observed, arrival, true
	return f
}

func TestMonitoringMergesGPSWitnessesAcrossFormats(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s := New(1)
	for _, source := range []string{"first", "second"} {
		s.Apply(&ingest.RawFrame{Source: source, Recv: now.Add(-5 * time.Second),
			GnssID: gnss.GPS, SvID: 5, Words: sf1Words(85)})
	}
	for _, tc := range []struct {
		source, block string
		age           time.Duration
	}{
		{"third", sbfGPSL1, 3 * time.Second},
		{"third", sbfGPSL5MT12, time.Second},
		{"third", sbfGPSL1, time.Minute},
		{"first", sbfGPSL1, 2 * time.Second},
	} {
		s.Apply(gpsSBFFrame(t, tc.block, tc.source, now.Add(-tc.age), now))
	}
	for _, tc := range []struct {
		at   time.Time
		want []int64
	}{
		{now, []int64{now.Unix() - 1, now.Unix() - 2, now.Unix() - 5}},
		{now.Add(58 * time.Second), []int64{now.Unix() - 1, now.Unix() - 2}},
		{now.Add(59 * time.Second), []int64{now.Unix() - 1}},
		{now.Add(time.Minute), nil},
	} {
		s.Expire(tc.at, time.Minute)
		got := s.MonitoringSatellites(tc.at)
		if len(got) != 1 || got[0].Name != "G05" || !slices.Equal(got[0].WitnessTimes, tc.want) {
			t.Fatalf("at %s got %+v, want G05 times %v", tc.at, got, tc.want)
		}
	}
}

func TestSBFNavigationSatelliteSignals(t *testing.T) {
	const (
		l5MT10  = "24404e31b30f3c0000000000000005010004000000a0148b00041e010000c8000000000000000000000000000000000000000000b605000000006093"
		l5MT11  = "24405b44b30f3c0000000000000005010004000000b0148b0000c800000000000000000000000000000000000000000000000000cf01000000000019"
		l2MT10  = "24401e75b20f3c0000000000000005010003000000a0148b00041e010000c8000000000000000000000000000000000000000000b605000000006093"
		l2MT11  = "24400b00b20f3c0000000000000005010003000000b0148b0000c800000000000000000000000000000000000000000000000000cf01000000000019"
		badCRC  = "2440c939b30f3c0000000000000006010004000000a0188b00041e010000c8000000000000000000000000000000000000000000860000000000a06e"
		wrongSV = "24409d70b30f3c0000000000000007010004000000a0148b00041e010000c8000000000000000000000000000000000000000000b605000000006093"
	)
	s := New(2)
	now := time.Unix(1700000000, 0)
	apply := func(block string, age time.Duration) {
		s.Apply(gpsSBFFrame(t, block, "receiver", now.Add(-age), now))
	}
	apply(sbfGPSL1, time.Second)
	apply(sbfGPSL5MT12, 2*time.Second)
	apply(sbfGPSL5MT12, 10*time.Second)
	apply(badCRC, 0)
	apply(wrongSV, 0)
	rows := s.FeedSVs(now)
	l5, ok := rows["G05@6"]
	if len(rows) != 2 || !ok || l5.LastSeenS != 2 || l5.HealthCode != 0 || l5.IOD != nil || l5.XM != nil || l5.Conf != 0 {
		t.Fatalf("reception-only rows: %+v", rows)
	}
	if got := s.DecodedSVs(now); len(got) != 0 {
		t.Fatalf("receipt reached integrity detector: %+v", got)
	}
	apply(l5MT10, time.Second)
	apply(l5MT11, 0)
	apply(l2MT10, 2*time.Second)
	apply(l2MT11, time.Second)
	// A u-blox and a Septentrio report the same L2C message. The u-blox tags it
	// L2 CM (sigId 4), as the ZED-F9P capture in ingest/testdata does.
	s.Apply(cnavStateFrame(gnss.GPS, 5, 4, cnavMT10(5, 2288, 1, 0, 400), now))
	rows = s.FeedSVs(now)
	l2, l5 := rows["G05@4"], rows["G05@6"]
	if len(rows) != 3 || l2.HealthCode != 1 || l2.Conf != 2 || l5.HealthCode != 3 || l5.IOD == nil || l5.Alert == nil {
		t.Fatalf("per-carrier CNAV data: %+v", rows)
	}
	if caps := s.FeedStationCapabilities(now)["receiver"]; len(caps) != 3 || caps[0].Count != 1 || caps[1].Count != 2 || caps[2].Count != 4 {
		t.Fatalf("each accepted page must count once: %+v", caps)
	}
	if g := s.FeedGlobal(now); g.TotalLiveSVs != 1 || g.TotalLiveSignals != 3 || g.Counts["gps_sigs"] != 3 || g.LastSeen != now.Unix() {
		t.Fatalf("global disagrees with signal rows: %+v", g)
	}
	s.Expire(now.Add(10*time.Minute), 5*time.Minute)
	if len(s.FeedSVs(now)) != 0 || s.FeedGlobal(now).TotalLiveSignals != 0 {
		t.Fatal("expired satellite signals still published")
	}
}

func TestMonitoringScopeForSBF(t *testing.T) {
	s := New(1)
	now := time.Now()
	for _, page := range []ingest.SBFNavigationPage{
		{System: gnss.GPS, SvID: 33}, {System: gnss.GLONASS, SvID: 25},
		{System: gnss.SBAS, SvID: 120}, {System: gnss.NavIC, SvID: 15},
	} {
		s.recordReception(page.System, page.SvID, page.Signal, "station", now)
	}
	if got := s.MonitoringSatellites(now); len(got) != 0 {
		t.Fatalf("out-of-scope satellites on map: %+v", got)
	}
}

func TestMonitoringOldOrbitCannotBecomeCurrentByReceptionOrPropagation(t *testing.T) {
	now := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	cases := []string{
		"old rebroadcast", "week rollover", "unknown week", "wrong week",
		"unpropagated changeover", "reused issue before propagation",
		"old GLONASS", "GLONASS changeover before propagation", "day rollover",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			s := New(1)
			key := Key{G: gnss.BeiDou, Sv: 6}
			st := &svState{key: key, haveEph: true, ephAt: now, eph: kepler.Ephemeris{Toe: towFor(key.G, now)},
				haveWN: true, havePos: true, pos: gnss.ECEF{X: 29600000}, posAt: now, posOrbitAt: now,
				seenBy: map[string]time.Time{"station": now}}
			switch name {
			case "old rebroadcast":
				st.eph.Toe = towFor(key.G, now.Add(-78*time.Hour))
			case "week rollover":
				st.ephAt = now.Add(-7 * 24 * time.Hour)
				st.posOrbitAt = st.ephAt
			case "unknown week":
				st.haveWN = false
			case "wrong week":
				st.wnMismatch = true
			case "unpropagated changeover":
				st.iod = 1
			case "reused issue before propagation":
				st.posOrbitAt = now.Add(-time.Minute)
			case "old GLONASS", "GLONASS changeover before propagation", "day rollover":
				key.G, st.key.G = gnss.GLONASS, gnss.GLONASS
				st.haveEph, st.haveGloEph = false, true
				st.gloTbAt = now
				st.posOrbitAt = now
				st.gloEph = glonass.Ephemeris{Tb: gloTOD(now.Add(-time.Hour))}
				switch name {
				case "GLONASS changeover before propagation":
					st.gloEph.Tb = gloTOD(now)
					st.posOrbitAt = now.Add(-time.Minute)
				case "day rollover":
					st.gloTbAt = now.Add(-24 * time.Hour)
					st.posOrbitAt = st.gloTbAt
					st.gloEph.Tb = gloTOD(now)
				}
			}
			s.shardFor(key).m[key] = st
			got := s.MonitoringSatellites(now)
			if len(got) != 1 || len(got[0].WitnessTimes) != 1 || got[0].Position != nil {
				t.Fatalf("old geometry became current or fresh witness vanished: %+v", got)
			}
		})
	}
}

func TestMonitoringUsesFreshSignalWhenPrimaryOrbitIsOld(t *testing.T) {
	now := time.Now()
	s := New(1)
	for _, sig := range []int{0, 8} {
		key := Key{G: gnss.BeiDou, Sv: 6, Sig: sig}
		toe := towFor(key.G, now)
		if sig == 0 {
			toe = towFor(key.G, now.Add(-78*time.Hour))
		}
		s.shardFor(key).m[key] = &svState{key: key, haveEph: true, ephAt: now, eph: kepler.Ephemeris{Toe: toe},
			haveWN: true, havePos: true, pos: gnss.ECEF{X: 29600000, Y: float64(sig)}, posAt: now, posOrbitAt: now,
			seenBy: map[string]time.Time{"station": now}}
	}
	got := s.MonitoringSatellites(now)
	if len(got) != 1 || got[0].Position == nil || got[0].Position[1] != 8 || len(got[0].WitnessTimes) != 1 {
		t.Fatalf("fresh alternate signal was not selected: %+v", got)
	}
}
