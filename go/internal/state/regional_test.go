package state

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
)

func regionalNav(t *testing.T, sf int, at time.Time, src string, epoch int) *ingest.RawFrame {
	t.Helper()
	b := make([]byte, 40)
	setAbsBits(b, 8, 17, uint64(4400+sf))
	setAbsBits(b, 27, 2, uint64(sf-1))
	switch sf {
	case 1:
		setAbsBits(b, 90, 16, uint64(epoch))
		setAbsBits(b, 136, 8, 17)
		setAbsBits(b, 154, 1, 1)
	case 2:
		setAbsBits(b, 62, 16, uint64(epoch))
		setAbsBits(b, 110, 32, 6490<<19)
	case 3, 4:
		setAbsBits(b, 30, 6, 18)
		setAbsBits(b, 256, 6, 14)
	}
	setAbsBits(b, 262, 24, uint64(frame.CRC24QBits(b, 0, 262)))
	b[39] = 0xff
	f := sbfNavFixture(t, 4093, 222, 15, 1, 0, b)
	f.Source, f.Recv = src, at
	return f
}

func TestRegionalNavigation(t *testing.T) {
	now := bcnav1TestTime
	s := New(2)
	for sf := 1; sf <= 4; sf++ {
		at := now.Add(time.Duration(sf-1) * 12 * time.Second)
		f := regionalNav(t, sf, at, "p3", 3312)
		s.Apply(f)
		row := s.FeedSVs(at)["I14@0"]
		if row.NavICL5 == nil || row.NavICL5.Subframe != sf || row.HealthCode != 0 || row.QZSSL6 != nil {
			t.Fatalf("SF%d: %+v", sf, row)
		}
		if sf >= 2 && (row.NavICPair == nil || row.NavICPair.Orbit.SqrtA != 6490 || row.NavICPair.Clock.IODEC != 17 || !row.NavICPair.Clock.L5Bad) {
			t.Fatalf("unmatched SF%d", sf)
		}
	}
	if got := s.FeedStationCapabilities(now.Add(36 * time.Second))["p3"]; len(got) != 1 || got[0].Gnss != 7 || got[0].Count != 4 {
		t.Fatalf("capabilities %+v", got)
	}
	s.Apply(regionalNav(t, 1, now, "p3", 1))
	if s.FeedSVs(now.Add(37 * time.Second))["I14@0"].NavICL5.Subframe != 4 {
		t.Fatal("late page rewound live state")
	}
	if len(s.DecodedSVs(now)) != 0 {
		t.Fatal("regional message entered integrity evidence")
	}
	if r := s.FeedSVs(now.Add(2 * time.Minute))["I14@0"]; r.NavICPair != nil || r.NavICL5 != nil {
		t.Fatal("stale page")
	}
	s.Expire(now.Add(time.Hour), time.Minute)
	if len(s.FeedSVs(now)) != 0 || len(s.regional) != 0 {
		t.Fatal("expired page survived")
	}
}

func TestRegionalRejectsCrossedNavIC(t *testing.T) {
	now := bcnav1TestTime
	for i := 0; i < 5; i++ {
		s := New(1)
		first := regionalNav(t, 1, now, "p3", 3312)
		second := regionalNav(t, 2, now.Add(time.Second*12), "p3", 3312)
		switch i {
		case 0:
			second.Source = "other"
		case 1:
			second.Session = "next"
		case 2:
			second = regionalNav(t, 2, second.Recv, "p3", 3313)
		case 3:
			second.Recv = now.Add(30 * time.Second)
		case 4:
			second.Recv = now.Add(-time.Second)
		}
		s.Apply(first)
		s.Apply(second)
		if r := s.FeedSVs(now.Add(time.Second * 36))["I14@0"]; r.NavICPair != nil {
			t.Fatalf("case %d paired", i)
		}
	}
	s := New(1)
	m := regionalNav(t, 3, now, "p3", 0)
	s.Apply(rewrapSBF(t, m, func(b []byte) { b[6] = 191 }))
	s.Apply(rewrapSBF(t, m, func(b []byte) { b[14] ^= 1 }))
	if len(s.FeedSVs(now)) != 0 || len(s.FeedStationCapabilities(now)["p3"]) != 0 {
		t.Fatal("bad NavIC page counted")
	}
}

func TestRegionalL6(t *testing.T) {
	// Shortened RS test vectors generated from synthetic zero-filled payloads.
	now := bcnav1TestTime
	s := New(2)
	for _, v := range []struct {
		block                       int
		source                      byte
		prefix, check, key, channel string
	}{
		{4270, 1, "1acffc1dc1a0", "f010e5a616adb253fcaf3fd19a20de7a6898724118e78f0b6419edcbe8d01bc3", "J01@64", "L6D"},
		{4271, 2, "1acffc1dcb4180", "e717d92a31443add6d54698eb6f2ed97c3d38eaf635a04b574faf77be85df430", "J01@65", "L6E"},
	} {
		b := make([]byte, 252)
		if _, err := hex.Decode(b, []byte(v.prefix)); err != nil {
			t.Fatal(err)
		}
		if _, err := hex.Decode(b[218:], []byte(v.check)); err != nil {
			t.Fatal(err)
		}
		f := sbfNavFixture(t, v.block, 181, v.source, 1, 16, b)
		s.Apply(rewrapSBF(t, f, func(body []byte) { body[6]++ }))
		s.Apply(rewrapSBF(t, f, func(body []byte) { body[8]++ }))
		s.Apply(rewrapSBF(t, f, func(body []byte) { body[222] ^= 1 }))
		otherBlock, otherSource := 4270, byte(1)
		if v.block == 4270 {
			otherBlock, otherSource = 4271, 2
		}
		s.Apply(sbfNavFixture(t, otherBlock, 181, otherSource, 1, 0, b))
		s.Apply(f)
		r := s.FeedSVs(now)[v.key]
		if r.QZSSL6 == nil || r.QZSSL6.Channel != v.channel || r.HealthCode != 0 || r.NavICL5 != nil {
			t.Fatalf("%s %+v", v.key, r)
		}
	}
	caps := s.FeedStationCapabilities(now)["mosaic"]
	if len(s.FeedSVs(now)) != 2 || len(s.DecodedSVs(now)) != 0 || len(caps) != 2 || caps[0].Count != 1 || caps[1].Count != 1 {
		t.Fatalf("bad page credited: %+v", caps)
	}
	s.Reset()
	if len(s.regional) != 0 || len(s.FeedSVs(now)) != 0 {
		t.Fatal("regional state survived reset")
	}
}
