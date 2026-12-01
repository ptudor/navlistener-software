package state

import (
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
)

// A u-blox receiver's frames of signals without full navigation decoding count
// as reception by the rule a Septentrio receiver's verified pages follow. E5b
// additionally decodes its signal-specific SHS/DVS/SISA subset without
// pretending its deferred ephemeris/clock path exists.
func TestUbloxUndecodedSignalsCountAsReception(t *testing.T) {
	data, err := os.ReadFile("../ingest/testdata/f9p_capture.ubx")
	if err != nil {
		t.Skip(err)
	}
	now := time.Now()
	s := New(4)
	delivered := map[[2]int]uint64{}
	e5b := map[int]bool{}
	for i := 0; i+8 <= len(data); {
		if data[i] != 0xB5 || data[i+1] != 0x62 {
			i++
			continue
		}
		n := int(binary.LittleEndian.Uint16(data[i+4:]))
		if i+8+n > len(data) {
			break
		}
		p := data[i+6 : i+6+n]
		if data[i+2] == 0x02 && data[i+3] == 0x13 && n >= 8 && n == 8+4*int(p[4]) {
			words := make([]uint32, p[4])
			for w := range words {
				words[w] = binary.LittleEndian.Uint32(p[8+4*w:])
			}
			delivered[[2]int{int(p[0]), int(p[2])}]++
			if p[0] == 2 && p[2] == 5 {
				e5b[int(p[1])] = true
			}
			s.Apply(&ingest.RawFrame{Recv: now, Source: "f9p", GnssID: gnss.GNSSID(p[0]), SvID: int(p[1]),
				SigID: int(p[2]), FreqID: int(p[3]), Words: words})
		}
		i += 8 + n
	}
	if delivered[[2]int{2, 5}] != 1324 || len(e5b) == 0 {
		t.Fatalf("fixture changed: %d E5b pages from %d satellites", delivered[[2]int{2, 5}], len(e5b))
	}
	counted := map[CapSignal]uint64{}
	for _, c := range s.FeedStationCapabilities(now)["f9p"] {
		counted[CapSignal{Gnss: c.Gnss, Sig: c.Sig}] = c.Count
	}
	// Every E5b page passes the I/NAV check, so every one is counted.
	if counted[CapSignal{Gnss: 2, Sig: 5}] != delivered[[2]int{2, 5}] {
		t.Fatalf("E5b pages counted %d of %d delivered", counted[CapSignal{Gnss: 2, Sig: 5}], delivered[[2]int{2, 5}])
	}
	rows := s.FeedSVs(now)
	decoded := s.DecodedSVs(now)
	l2of, l2ofHealth := 0, 0
	for name, row := range rows {
		switch {
		case row.GnssID == 2 && row.SigID == 5:
			if !e5b[row.SvID] || row.IOD != nil || row.XM != nil || row.Osnma != nil {
				t.Fatalf("E5b row %s invented deferred navigation data: %+v", name, row)
			}
			delete(e5b, row.SvID)
			_, integrity := decoded[name]
			if row.GalileoSISStatus == "" {
				if row.HealthCode != 0 || integrity {
					t.Fatalf("incomplete E5b row %s classified or reached detector: %+v", name, row)
				}
			} else if row.GalileoSHS == nil || row.GalileoDVS == nil || !integrity {
				t.Fatalf("decoded E5b status row %s missing inputs/detector evidence: %+v", name, row)
			}
		case row.GnssID == 6 && row.SigID == 2:
			l2of++
			// An L2OF string is decoded into the satellite's @0 entry. Once one has
			// carried the health words, the L2OF row serves that health and nothing else.
			// The @0 row itself waits for a complete ephemeris.
			if row.HealthCode != 0 {
				l2ofHealth++
				if l1, ok := rows[Key{G: gnss.GLONASS, Sv: row.SvID}.Name()]; ok &&
					(row.HealthCode != l1.HealthCode || row.HealthSubcode != l1.HealthSubcode) {
					t.Fatalf("L2OF row %s health %d/%d beside L1OF %d/%d", name, row.HealthCode, row.HealthSubcode, l1.HealthCode, l1.HealthSubcode)
				}
			}
			if _, integrity := decoded[name]; integrity || row.EphAgeM != nil || row.XM != nil {
				t.Fatalf("L2OF row %s duplicated the satellite's orbit or reached the detector: %+v", name, row)
			}
		}
	}
	if len(e5b) != 0 {
		t.Fatalf("satellites heard on E5b with no E5b row: %v", e5b)
	}
	if l2of == 0 || l2ofHealth == 0 {
		t.Fatalf("GLONASS L2OF rows: %d, with the health their strings carried: %d", l2of, l2ofHealth)
	}
	if g := s.FeedGlobal(now); g.TotalLiveSignals != len(rows) {
		t.Fatalf("global counts %d signals, the feed has %d rows", g.TotalLiveSignals, len(rows))
	}
}

func TestBeiDouUndecodedSubframesNeedTheirParity(t *testing.T) {
	now := time.Now()
	s := New(1)
	subframe := func(fill uint32) []uint32 {
		words := make([]uint32, 10)
		for i := range words {
			words[i] = (fill + uint32(i)*0x01234567) & 0x3FFFFFF0
		}
		frame.StampBeiDouD1BCH(words)
		return words
	}
	apply := func(sv, sig int, words []uint32) {
		s.Apply(&ingest.RawFrame{Recv: now, Source: "x20", GnssID: gnss.BeiDou, SvID: sv, SigID: sig, Words: words})
	}
	apply(1, 1, subframe(0x1111_1110))  // B1I D2 from a GEO
	apply(1, 3, subframe(0x2222_2220))  // B2I D2 from the same GEO
	apply(24, 2, subframe(0x0333_3330)) // B2I D1
	apply(2, 10, subframe(0x0555_5550)) // B3I D2
	broken := subframe(0x0666_6660)
	broken[3] ^= 1 << 12
	apply(3, 1, broken)             // a flipped information bit
	apply(4, 1, subframe(0x77)[:9]) // short

	want := map[CapSignal]uint64{{Gnss: 3, Sig: 0}: 1, {Gnss: 3, Sig: 2}: 2, {Gnss: 3, Sig: 4}: 1}
	caps := s.FeedStationCapabilities(now)["x20"]
	if len(caps) != len(want) {
		t.Fatalf("capabilities: %+v", caps)
	}
	for _, c := range caps {
		if want[CapSignal{Gnss: c.Gnss, Sig: c.Sig}] != c.Count {
			t.Fatalf("capability %d:%d counted %d: %+v", c.Gnss, c.Sig, c.Count, caps)
		}
	}
	rows := s.FeedSVs(now)
	for _, name := range []string{"C01@0", "C01@2", "C24@2", "C02@4"} {
		if row, ok := rows[name]; !ok || row.HealthCode != 0 || row.IOD != nil {
			t.Fatalf("row %s: %+v (%v) of %d rows", name, row, ok, len(rows))
		}
	}
	if len(rows) != 4 || len(s.DecodedSVs(now)) != 0 {
		t.Fatalf("rows %d, detector rows %d", len(rows), len(s.DecodedSVs(now)))
	}
	// The GEO is on the coverage map and in the station's satellite count.
	heard := map[string]int{}
	for _, sat := range s.MonitoringSatellites(now) {
		heard[sat.Name] = len(sat.WitnessTimes)
	}
	if heard["C01"] != 1 || heard["C24"] != 1 || heard["C02"] != 1 || heard["C03"] != 0 || heard["C04"] != 0 {
		t.Fatalf("coverage witnesses: %v", heard)
	}
	if got := s.StationSatellites(now)["x20"].Heard; got != 3 {
		t.Fatalf("satellites heard = %d, want the three with a verified subframe", got)
	}
}
