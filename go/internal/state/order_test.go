package state

import (
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
)

func TestNavigationPageOrder(t *testing.T) {
	s := New(4)
	key := Key{G: gnss.GPS, Sv: 5}
	now := time.Unix(1700000000, 0)
	send := func(src string, seq uint64, seconds int, words []uint32) {
		f := gpsFrame(words, now.Add(time.Duration(seconds)*time.Second))
		f.Source, f.Session, f.HasSeq, f.Seq = src, "boot", true, seq
		f.RecvLocal = now.Add(30 * time.Second)
		s.Apply(f)
	}
	send("a", 100, 0, sf1Words(255))
	send("a", 102, 1, sf2Words(255, 205075516))
	send("a", 103, 2, sf3Words(255))
	warning := sf1WordsHealth(255, 1)
	warning[1] |= 1 << 12
	frame.StampGPSLNAVParity(warning)
	send("a", 105, 4, warning)
	st := s.shardFor(key).m[key]
	if st.health != 1 || !st.alert || st.iod != 255 {
		t.Fatalf("setup %d %v %d", st.health, st.alert, st.iod)
	}
	send("a", 90, -16, sf1Words(254))
	send("a", 106, -15, sf2Words(254, 205076516))
	send("a", 107, -14, sf3Words(254))
	send("a", 101, 5, sf1Words(254))
	if st.health != 1 || !st.alert || st.iod != 255 || st.orbitDiscoValid || st.sf2.IODE != 255 {
		t.Fatal("delayed issue regressed live state")
	}
	send("a", 110, 6, sf1Words(255))
	if st.health != 0 || st.alert {
		t.Fatal("same-issue update lost")
	}
	send("a", 112, 8, sf2Words(0, 205077516))
	send("a", 113, 9, sf1Words(0))
	send("a", 108, 3, sf1Words(255))
	send("a", 115, 11, sf3Words(0))
	if st.iod != 0 || !st.orbitDiscoValid {
		t.Fatal("issue wrap lost")
	}
	send("b", 1, -7, warning)
	if st.health != 1 || !st.alert {
		t.Fatal("independent skew rejected")
	}
}

func TestRFPathOrder(t *testing.T) {
	s := New(1)
	at := time.Unix(1800000000, 0)
	send := func(seq uint64, stamp, local int, block, agc, jam int) {
		gain := -agc
		s.Apply(&ingest.RawFrame{Source: "a", Session: "boot", HasSeq: true, Seq: seq, RecvStamped: true,
			Recv: at.Add(time.Duration(stamp) * time.Second), RecvLocal: at.Add(time.Duration(local) * time.Second),
			RF: &ingest.RawRF{Bands: []ingest.RFBand{{Block: block, AGC: agc, JamState: jam, AntStatus: jam}},
				Status: &ingest.SBFReceiverStatus{FrontEnds: []ingest.SBFFrontEnd{{ID: uint8(block), GainDB: &gain, Locked: true}}}}})
	}
	send(1, 0, 0, 0, 5000, 1)
	st := s.rf["a"]
	band := st.bands[0]
	band.baseline = 5000
	band.haveBaseline = true
	send(3, 2, 2, 0, 1000, 3)
	n, learned := len(band.current), len(st.frontEnds[0].current)
	send(2, 1, 3, 0, 5000, 1)
	send(3, 2, 4, 0, 1000, 3)
	if st.interference.value != "critical" || len(st.interference.edges) != 1 || band.jamState != 3 || band.agc != 1000 ||
		!band.lastSeen.Equal(at.Add(2*time.Second)) || !band.departedSince.Equal(band.lastSeen) ||
		st.frontEnds[0].gainDB != -1000 || len(band.current) != n || len(st.frontEnds[0].current) != learned ||
		!st.lastSeen.Equal(at.Add(4*time.Second)) {
		t.Fatal("reordered or duplicate sample changed state")
	}
	send(4, 2, 5, 1, 5000, 1)
	if st.frontEnds[1] == nil || st.bands[1] == nil || st.interference.value != "critical" {
		t.Fatal("independent path")
	}
	send(6, 6, 6, 0, 5000, 1)
	if st.interference.value != "clear" || band.jamState != 1 || !band.departedSince.IsZero() {
		t.Fatal("new clear lost")
	}
}
