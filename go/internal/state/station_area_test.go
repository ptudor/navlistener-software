package state

import (
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
)

func TestPortableStationArea(t *testing.T) {
	at := time.Date(2026, 5, 1, 4, 0, 0, 0, time.UTC)
	profile, err := integrity.InstallationDefaults(integrity.PortableTest)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := NewIntegrityConfig(integrity.DefaultProfile(), map[string]integrity.StationProfile{"radio": profile})
	if err != nil {
		t.Fatal(err)
	}
	private, public := New(1), New(1)
	private.SetIntegrity(cfg)
	public.SetIntegrity(cfg)
	public.ConfigurePublicStations(map[string]config.PublicStation{"radio": {DerivedLocation: true}})
	ctx := identity.NewPrivateContext("radio", identity.CredentialLocalDial)
	ctx.Publication.AggregateUse = identity.AggregatePublicAttributed
	ctx.Publication.StationMetadata = identity.MetadataFull
	ctx.Publication.Revision = "p1"
	ctx.OrganizationID = "org"
	give := func(sec int, deg float64, age time.Duration) {
		now := at.Add(time.Duration(sec) * time.Second)
		f := &ingest.RawFrame{Source: "radio", Observer: ctx, Recv: now, Solution: &ingest.ReceiverSolution{PVT: &ingest.SolutionPVT{TOWMS: uint32(gpsTOW(now.Add(-age)) * 1000), LatE7: int32(deg * 1e7), LonE7: 10000123, FixType: 3, FixFlags: 1, HAccMM: 1000, VAccMM: 1000, SAccMMS: 500, NumSV: 7}}}
		private.Apply(f)
		public.RecordPublicStation(f)
		if private.AcceptedMobileFix(f) {
			public.RecordDerivedPosition(f)
		}
	}
	check := func(sec int, want bool, lat float64) {
		t.Helper()
		p, ok := public.PublicStationPosition("radio", at.Add(time.Duration(sec)*time.Second))
		if ok != want || ok && (p.LatDeg != lat || p.LonDeg != 1 || p.Source != "derived" || p.HeightM != nil || p.PrecisionDeg == nil || *p.PrecisionDeg != 0.1) {
			t.Fatalf("at %d got %+v, %v", sec, p, ok)
		}
	}
	give(0, 10.04998, 0)
	give(1, 10.04998, 0)
	check(1, false, 0)
	give(2, 10.04998, 0)
	check(2, true, 10)
	give(3, 10.05006, 0)
	check(3, true, 10)
	give(60, 42, 0)
	check(60, true, 10)
	give(61, 42, 0)
	give(62, 42, 0)
	check(62, true, 42)
	give(663, 42, 24*time.Hour)
	check(663, false, 0)
	ctx.Publication.AggregateUse = identity.AggregatePublicAnonymous
	ctx.Publication.StationMetadata = identity.MetadataNone
	give(700, 42, 0)
	give(701, 42, 0)
	give(702, 42, 0)
	check(702, false, 0)
}
