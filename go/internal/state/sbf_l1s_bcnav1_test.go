package state

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// Build revision-zero wire blocks using the SBF guide's NAVBits layout.
// The source data are broadcasts captured on u-blox, wrapped here for SBF.
func sbfNavFixture(t *testing.T, id int, svid, source, crc2, crc3 byte, wire []byte) *ingest.RawFrame {
	t.Helper()
	body := make([]byte, 12+len(wire))
	body[6], body[7], body[8], body[9] = svid, crc2, crc3, source
	for i := 0; i < len(wire); i += 4 {
		binary.LittleEndian.PutUint32(body[12+i:], binary.BigEndian.Uint32(wire[i:]))
	}
	block := sbfBlock(uint16(id), body)
	f, err := ingest.RestoreSBF(id, body, block[:8])
	if err != nil {
		t.Fatal(err)
	}
	f.Source, f.Recv = "mosaic", bcnav1TestTime
	return f
}

func sbfFixtureBytes(words []uint32) []byte {
	wire := make([]byte, len(words)*4)
	for i, w := range words {
		binary.BigEndian.PutUint32(wire[i*4:], w)
	}
	return wire
}

func TestSBFQZSRawL1SFeed(t *testing.T) {
	s, ubx := New(4), New(4)
	for _, words := range l1sTestAll() {
		wire := sbfFixtureBytes(words)
		wire[31] |= 0x3f // SBF leaves the bottom six bits undefined.
		s.Apply(sbfNavFixture(t, 4228, 182, 33, 1, 0, wire))
		ubx.Apply(l1sTestFrame("x20", 2, bcnav1TestTime, words))
	}
	if got, want := s.FeedL1S(bcnav1TestTime), ubx.FeedL1S(bcnav1TestTime); got == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("SBF feed %+v does not match SFRBX %+v", got, want)
	}
	if caps := s.FeedStationCapabilities(bcnav1TestTime)["mosaic"]; len(caps) != 1 || caps[0].Gnss != 5 || caps[0].Sig != 1 || caps[0].Count != uint64(len(l1sTestAll())) {
		t.Fatalf("capabilities = %+v", caps)
	}
	s = New(4)
	wire := sbfFixtureBytes(l1sTestReport)
	s.Apply(sbfNavFixture(t, 4228, 182, 33, 0, 0, wire))
	wire[20] ^= 1
	s.Apply(sbfNavFixture(t, 4228, 182, 33, 1, 0, wire))
	if s.FeedL1S(bcnav1TestTime) != nil || len(s.FeedStationCapabilities(bcnav1TestTime)["mosaic"]) != 0 {
		t.Fatal("failed L1S page recorded")
	}
}

func TestSBFBDSRawB1CSubframes(t *testing.T) {
	// 9 bytes of BCH, then 75+75 and 33+33 bytes of systematic data and parity.
	// Set all parity and three unused bytes to a nonzero pattern.
	base := bytes.Repeat([]byte{0xad}, 228)
	copy(base[:9], sbfFixtureBytes(bcnav1TestSubframe1))
	copy(base[9:84], sbfFixtureBytes(bcnav1TestSubframe2))
	copy(base[159:192], sbfFixtureBytes(bcnav1TestPage1))
	for _, tc := range []struct {
		name             string
		svid, crc2, crc3 byte
		corrupt          int
		decoded          int
		orbit, health    bool
	}{
		{"complete", 170, 1, 1, -1, 3, true, true},
		{"SF2 receiver failure", 170, 0, 1, -1, 2, false, true},
		{"SF3 receiver failure", 170, 1, 0, -1, 2, true, false},
		{"both receiver failures", 170, 0, 0, -1, 1, false, false},
		{"SF2 broadcast failure", 170, 1, 1, 10, 2, false, true},
		{"SF3 broadcast failure", 170, 1, 1, 160, 2, true, false},
		{"invalid BCH", 170, 1, 1, 1, 0, false, false},
		{"wrong satellite", 171, 1, 1, -1, 0, false, false},
		{"reserved SF3 flag", 170, 1, 2, -1, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(4)
			decoded := metrics.DecodeTotal.WithLabelValues("3", "bcnav1")
			before := testutil.ToFloat64(decoded)
			wire := append([]byte(nil), base...)
			if tc.corrupt >= 0 {
				wire[tc.corrupt] ^= 1
			}
			s.Apply(sbfNavFixture(t, 4218, tc.svid, 13, tc.crc2, tc.crc3, wire))
			now := bcnav1TestTime
			if got := testutil.ToFloat64(decoded) - before; got != float64(tc.decoded) {
				t.Fatalf("accepted %g subframes, want %d", got, tc.decoded)
			}
			caps := s.FeedStationCapabilities(now)["mosaic"]
			if tc.decoded == 0 {
				if len(caps) != 0 || len(s.FeedSVs(now)) != 0 {
					t.Fatal("invalid block recorded")
				}
				return
			}
			if len(caps) != 1 || caps[0].Gnss != 3 || caps[0].Sig != 5 || caps[0].Count != 1 {
				t.Fatalf("capabilities = %+v", caps)
			}
			row := s.FeedSVs(now)["C30@6"]
			if (row.IOD != nil) != tc.orbit || (tc.orbit && *row.IOD != 13) {
				t.Fatalf("orbit IOD = %v", row.IOD)
			}
			if !tc.orbit {
				// Supply just the missing orbit so any already accepted health page becomes visible.
				s.Apply(bcnav1TestFrame("x20", 30, now, bcnav1TestSubframe2))
				row = s.FeedSVs(now)["C30@6"]
			}
			if (row.Bdgim != nil) != tc.health || (row.Dif != nil) != tc.health || (tc.health && (*row.Bdgim)[0] != 19.375) {
				t.Fatalf("health = %v, BDGIM = %v", row.Dif, row.Bdgim)
			}
		})
	}
}
