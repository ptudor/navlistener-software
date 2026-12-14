package state

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/geo"
	"github.com/ptudor/gnss/physconst"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
)

func TestPerReceiverReceptionFieldsAndGeometry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(4)
	position := integrity.Surveyed{LatDeg: 32.44, LonDeg: -115.26, HeightM: 25}
	cfg, err := NewIntegrityConfig(integrity.DefaultProfile(), map[string]integrity.StationProfile{
		"roof": {Mode: integrity.ModeFixed, Position: &position},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.SetIntegrity(cfg)
	s.Apply(gpsFrame(sf1Words(85), now))
	s.Apply(gpsFrame(sf2Words(85, 205075516), now))
	s.Apply(gpsFrame(sf3Words(85), now))
	s.Propagate(now)
	s.Apply(&ingest.RawFrame{Source: "roof", Recv: now, RF: &ingest.RawRF{Sats: []ingest.SatCN0{{
		GnssID: 0, SvID: 5, Cn0: 47, ElevDeg: 30, Used: true,
		Extended: true, AziDeg: 123, PrResDM: -31, Quality: 6,
	}}}})

	row := s.FeedSVs(now.Add(2 * time.Second))["G05@0"]
	per := row.Perrecv["roof"]
	if per == nil || per.Cn0DBHz == nil || *per.Cn0DBHz != 47 || per.QI == nil || *per.QI != 6 ||
		per.PrResM == nil || *per.PrResM != -3.1 || per.Used == nil || !*per.Used ||
		per.LastSeenS == nil || *per.LastSeenS != 2 || per.AziDeg == nil || per.ElevDeg == nil {
		t.Fatalf("perrecv = %+v, want reception, quality, freshness and geometry", per)
	}
	ellipsoid, _ := physconst.For(gnss.GPS)
	wantAz, wantEl := geo.AzEl(gnss.ECEF{X: *row.XM, Y: *row.YM, Z: *row.ZM},
		geo.Geodetic{Lat: geo.Rad(position.LatDeg), Lon: geo.Rad(position.LonDeg), Height: position.HeightM}, ellipsoid.Datum)
	if math.Abs(*per.AziDeg-geo.Deg(wantAz)) > 1e-9 || math.Abs(*per.ElevDeg-geo.Deg(wantEl)) > 1e-9 {
		t.Fatalf("az/el = %.9f/%.9f, want %.9f/%.9f", *per.AziDeg, *per.ElevDeg, geo.Deg(wantAz), geo.Deg(wantEl))
	}
	encoded, err := json.Marshal(per)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "iono_cal") {
		t.Fatalf("reception-only entry invented ionosphere calibration: %s", encoded)
	}

	// Without a configured survey, retain valid receiver-reported angles.
	s.Apply(&ingest.RawFrame{Source: "unsurveyed", Recv: now, RF: &ingest.RawRF{Sats: []ingest.SatCN0{{
		GnssID: 0, SvID: 5, Cn0: 41, ElevDeg: 30, Extended: true, AziDeg: 123,
	}}}})
	fallback := s.FeedSVs(now.Add(2 * time.Second))["G05@0"].Perrecv["unsurveyed"]
	if fallback == nil || fallback.AziDeg == nil || *fallback.AziDeg != 123 || fallback.ElevDeg == nil || *fallback.ElevDeg != 30 {
		t.Fatalf("receiver angle fallback = %+v", fallback)
	}

	// An out-of-order snapshot cannot rewind reception or its age.
	s.Apply(&ingest.RawFrame{Source: "roof", Recv: now.Add(-time.Second), RF: &ingest.RawRF{Sats: []ingest.SatCN0{{GnssID: 0, SvID: 5, Cn0: 12}}}})
	per = s.FeedSVs(now.Add(3 * time.Second))["G05@0"].Perrecv["roof"]
	if per == nil || *per.Cn0DBHz != 47 || *per.LastSeenS != 3 {
		t.Fatalf("out-of-order reception replaced current snapshot: %+v", per)
	}
	if per := s.FeedSVs(now.Add(rfStaleAfter + time.Second))["G05@0"].Perrecv["roof"]; per != nil {
		t.Fatalf("stale perrecv retained: %+v", per)
	}
}

func TestDelayedReceptionPreservesObservationAge(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ctx := identity.NewPrivateContext("roof", identity.CredentialToken)
	ctx.OrganizationID = "operator"
	ctx.Publication.AggregateUse = identity.AggregatePublicAttributed
	ctx.Publication.StationMetadata = identity.MetadataCoarse
	ctx.Publication.Revision = "policy-1"
	for _, public := range []bool{false, true} {
		s := New(1)
		s.Apply(gpsFrame(sf1Words(85), now))
		s.Apply(gpsFrame(sf2Words(85, 205075516), now))
		s.Apply(gpsFrame(sf3Words(85), now))
		apply := s.Apply
		if public {
			apply = s.RecordPublicStation
		}
		for i, age := range []time.Duration{10, 30} {
			apply(&ingest.RawFrame{Source: "roof", Observer: ctx, RecvStamped: true,
				Recv: now.Add(-age * time.Second), RecvLocal: now.Add(time.Duration(i) * time.Second),
				RF: &ingest.RawRF{Sats: []ingest.SatCN0{{GnssID: 0, SvID: 5, Cn0: 42 - i}}}})
		}
		per := s.FeedSVs(now.Add(2 * time.Second))["G05@0"].Perrecv["roof"]
		if per == nil || per.Cn0DBHz == nil || *per.Cn0DBHz != 42 || per.LastSeenS == nil || *per.LastSeenS != 12 {
			t.Fatalf("public=%t delayed observation rewound reception: %+v", public, per)
		}
	}
}

func TestPublicReceptionIsAttributedAndSignalScoped(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(1)
	ctx := identity.NewPrivateContext("public-roof", identity.CredentialToken)
	ctx.OrganizationID = "operator"
	ctx.Publication.AggregateUse = identity.AggregatePublicAttributed
	ctx.Publication.StationMetadata = identity.MetadataCoarse
	ctx.Publication.Signals = []identity.Signal{{GnssID: int(gnss.GPS), SigID: 0}}
	ctx.Publication.Revision = "policy-1"
	s.RecordPublicStation(&ingest.RawFrame{Source: "public-roof", Observer: ctx, Recv: now, RF: &ingest.RawRF{Sats: []ingest.SatCN0{
		{GnssID: int(gnss.GPS), SvID: 5, Cn0: 40},
		{GnssID: int(gnss.Galileo), SvID: 14, Cn0: 42},
	}}})
	got := s.publicStations.receptions["public-roof"]
	if len(got.sats) != 1 || got.sats[0].GnssID != int(gnss.GPS) {
		t.Fatalf("public reception = %+v, want only the granted GPS signal", got)
	}
	if rows := s.FeedStationRF(now); len(rows) != 0 {
		t.Fatalf("public reception leaked RF security state: %+v", rows)
	}
	s.RecordPublicStation(&ingest.RawFrame{Source: "public-roof", Observer: ctx, Recv: now.Add(time.Second),
		MsgType: ingest.TelemReceptionData, RF: &ingest.RawRF{}})
	if got := s.publicStations.receptions["public-roof"]; !got.at.Equal(now.Add(time.Second)) || len(got.sats) != 0 {
		t.Fatalf("empty reception snapshot did not clear the previous sky: %+v", got)
	}

	ctx.Publication.AggregateUse = identity.AggregatePublicAnonymous
	ctx.Publication.StationMetadata = identity.MetadataNone
	ctx.ObserverID = "anonymous-roof"
	s.RecordPublicStation(&ingest.RawFrame{Source: "anonymous-roof", Observer: ctx, Recv: now.Add(time.Second), RF: &ingest.RawRF{Sats: []ingest.SatCN0{{GnssID: 0, SvID: 6, Cn0: 45}}}})
	if _, ok := s.publicStations.receptions["anonymous-roof"]; ok {
		t.Fatal("anonymous receipt acquired perrecv identity")
	}
}
