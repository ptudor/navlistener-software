package serve

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/integrity"
	"github.com/ptudor/navlistener/internal/state"
)

func publicPositionSource(id string, tier identity.StationMetadata) config.Source {
	ctx := identity.NewPrivateContext(id, identity.CredentialLocalDial)
	ctx.OrganizationID = "operator"
	ctx.Publication.AggregateUse = identity.AggregatePublicAttributed
	ctx.Publication.StationMetadata = tier
	ctx.Publication.Revision = "policy-1"
	return config.Source{Name: id, ObserverContext: ctx}
}

func TestPublicObserverPositionRespectsMetadataTier(t *testing.T) {
	coarse, full := publicPositionSource("coarse", identity.MetadataCoarse), publicPositionSource("full", identity.MetadataFull)
	sources := []config.Source{coarse, full}
	s := testServer(sources)
	coarsePosition := integrity.Surveyed{LatDeg: 32.44, LonDeg: -115.26, HeightM: 18}
	fullPosition := integrity.Surveyed{LatDeg: 37.4219, LonDeg: -122.0841, HeightM: 12.5}
	cfg, err := state.NewIntegrityConfig(integrity.DefaultProfile(), map[string]integrity.StationProfile{
		"coarse": {Mode: integrity.ModeFixed, Position: &coarsePosition},
		"full":   {Mode: integrity.ModeFixed, Position: &fullPosition},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.store.SetIntegrity(cfg)
	s.store.ConfigurePublicStationMetadata(sources)

	rows := s.observers(time.Now(), s.store, sources, identity.Audience{Kind: identity.AudiencePublic})
	if len(rows) != 2 {
		t.Fatalf("observers = %+v", rows)
	}
	if rows[0].PositionSource != "surveyed" || rows[0].LatDeg == nil || math.Abs(*rows[0].LatDeg-32.4) > 1e-12 || rows[0].LonDeg == nil || math.Abs(*rows[0].LonDeg-(-115.3)) > 1e-12 ||
		rows[0].PositionPrecDeg == nil || *rows[0].PositionPrecDeg != 0.1 || rows[0].HeightM != nil {
		t.Fatalf("coarse position = %+v", rows[0])
	}
	if rows[1].PositionSource != "surveyed" || rows[1].LatDeg == nil || *rows[1].LatDeg != fullPosition.LatDeg || rows[1].LonDeg == nil || *rows[1].LonDeg != fullPosition.LonDeg ||
		rows[1].HeightM == nil || *rows[1].HeightM != fullPosition.HeightM || rows[1].PositionPrecDeg != nil {
		t.Fatalf("full position = %+v", rows[1])
	}
	body, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"lat_deg":32.4`) || !strings.Contains(string(body), `"position_precision_deg":0.1`) ||
		!strings.Contains(string(body), `"height_m":12.5`) {
		t.Fatalf("position fields missing from observers JSON: %s", body)
	}
}
