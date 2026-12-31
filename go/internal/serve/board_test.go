package serve

import (
	"encoding/json"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"strings"
	"testing"
	"time"
)

func TestObserversBoardDetailsPrivateOnly(t *testing.T) {
	s := testServer(nil)
	now := time.Now()
	s.store.Apply(&ingest.RawFrame{Source: "sensor-only", Session: "abcdef0123456789abcdef0123456789", Recv: now, Details: &ingest.ObserverDetails{
		Boot:        &ingest.BoardBoot{ResetCode: 9, ResetReason: "brownout", JournalBoot: 91},
		Environment: &ingest.BoardEnvironment{}, EEPROM: &ingest.BoardEEPROM{BoardUIDKind: "serial128", BoardUID: "02000000000000000000000000000001"}}})
	private := s.observers(now, s.store, nil, identity.Audience{Kind: identity.AudienceOperator})
	if len(private) != 1 || private[0].Board == nil || private[0].ID != "sensor-only" {
		t.Fatal("sensor-only push station absent")
	}
	data, err := json.Marshal(private)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"mcp9808_c":null`) || !strings.Contains(string(data), `"board_uid":"02000000000000000000000000000001"`) {
		t.Fatal("unknown measurement/identity lost")
	}
	for _, field := range []string{`"session":"abcdef0123456789abcdef0123456789"`, `"reset_reason":"brownout"`, `"journal_boot":"91"`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("missing boot field %s", field)
		}
	}
	s.store.Apply(&ingest.RawFrame{Source: "timing-only", Recv: now, Details: &ingest.ObserverDetails{Timing: &ingest.BoardTiming{Clock: "esp_apb"}}})
	private = s.observers(now, s.store, nil, identity.Audience{Kind: identity.AudienceOperator})
	data, err = json.Marshal(private)
	if err != nil || !strings.Contains(string(data), `"clock":"esp_apb"`) {
		t.Fatal("private timing-only observer absent")
	}
	public := s.observers(now, s.store, nil, identity.Audience{Kind: identity.AudiencePublic})
	if len(public) != 0 {
		t.Fatal("public observer enumeration from private board")
	}
}

func TestPublicClientFirmwareUptimeAndVerifiedLock(t *testing.T) {
	s := testServer(nil)
	now := time.Now().UTC()
	s.store.ConfigurePublicStations(map[string]config.PublicStation{"station": {ClientStatus: true, ReceiverModel: "Test GNSS", Sensors: true}})
	ctx := identity.NewPrivateContext("station", identity.CredentialToken)
	ctx.Publication.AggregateUse, ctx.Publication.StationMetadata = identity.AggregatePublicAttributed, identity.MetadataCoarse
	ctx.ManufacturerAuthorityID = "manufacturer"
	ctx.HardwareTrust, ctx.CommissioningFingerprint = identity.HardwareTrustOpen, strings.Repeat("a", 64)
	f := &ingest.RawFrame{Source: "station", Session: "boot1", Observer: ctx, Recv: now, HasSeq: true, Seq: 1,
		Details: &ingest.ObserverDetails{Firmware: "1.0.0+7.abcdef1", UptimeMS: 9001, Update: &ingest.BoardUpdate{Profile: "trusted"}}}
	s.store.RecordPublicStation(f)
	public := identity.Audience{Kind: identity.AudiencePublic}
	rows := s.observers(now, s.store, nil, public)
	if len(rows) != 1 || rows[0].ID != "station" || rows[0].ReceiverModel != "Test GNSS" ||
		rows[0].UptimeS == nil || *rows[0].UptimeS != 9 || rows[0].FirmwareVersion != "1.0.0+7" ||
		rows[0].HardwareTrust != identity.HardwareTrustOpen || rows[0].LastSeen != nil ||
		rows[0].RF != nil || rows[0].Board != nil || rows[0].SensorReporting || rows[0].LatDeg != nil {
		t.Fatalf("incorrect status while GNSS is silent: %+v", rows)
	}
	if rows := s.observers(now.Add(12*time.Minute), s.store, nil, public); len(rows) != 0 {
		t.Fatalf("expired client-only row: %+v", rows)
	}
	client := func(stamp time.Time) observer {
		rows := s.observers(stamp, s.store, []config.Source{{Name: "station"}}, public)
		if len(rows) != 1 {
			t.Fatalf("expected one combined client and receiver row, got %+v", rows)
		}
		return rows[0]
	}
	if o := client(now); o.FirmwareVersion != "1.0.0+7" || o.UptimeS == nil || *o.UptimeS != 9 || o.HardwareTrust != identity.HardwareTrustOpen || o.Board != nil {
		t.Fatalf("incorrect public status or self-declared trust leaked: %+v", o)
	}
	f.Seq++
	f.Recv = now.Add(time.Second)
	f.Details = &ingest.ObserverDetails{UptimeMS: 10500}
	s.store.RecordPublicStation(f)
	f.Seq--
	f.Details.UptimeMS = 800
	s.store.RecordPublicStation(f)
	if o := client(f.Recv); o.FirmwareVersion != "1.0.0+7" || o.UptimeS == nil || *o.UptimeS != 10 {
		t.Fatalf("version lost or stale uptime: %+v", o)
	}
	f.Session = "boot2"
	f.Recv = now.Add(2 * time.Second)
	f.Seq = 1
	f.Observer.HardwareTrust = identity.HardwareTrustTrusted
	f.Details = &ingest.ObserverDetails{Firmware: "secret-local-tag", UptimeMS: 50}
	s.store.RecordPublicStation(f)
	if o := client(f.Recv); o.FirmwareVersion != "" || o.UptimeS == nil || *o.UptimeS != 0 || o.HardwareTrust != identity.HardwareTrustTrusted {
		t.Fatalf("new boot: %+v", o)
	}
	if o := client(now.Add(12 * time.Minute)); o.UptimeS != nil || o.HardwareTrust != "" {
		t.Fatal("stale status")
	}
	s.store.Reset()
	f.Observer.Publication.AggregateUse = identity.AggregatePublicAnonymous
	s.store.RecordPublicStation(f)
	if o := client(f.Recv); o.UptimeS != nil || o.HardwareTrust != "" {
		t.Fatal("anonymous or withdrawn status")
	}
}

func TestPublicSensorDisclosureRequiresAnAttributedRowAndOptIn(t *testing.T) {
	s := testServer(nil)
	now := time.Now().UTC()
	profile := config.PublicStation{ReceiverModel: "Example GNSS", CountryCode: "US", Sensors: true}
	s.store.ConfigurePublicStations(map[string]config.PublicStation{"station": profile, "quiet": profile})
	ctx := identity.NewPrivateContext("station", identity.CredentialToken)
	ctx.Publication.AggregateUse, ctx.Publication.StationMetadata = identity.AggregatePublicAttributed, identity.MetadataCoarse
	temp, pressure, current, shunt := 0.0, uint32(101325), 0.25, int32(-360)
	f := &ingest.RawFrame{Source: "station", Observer: ctx, Session: "private-boot", Recv: now, Details: &ingest.ObserverDetails{
		Boot:           &ingest.BoardBoot{ResetCode: 9, ResetReason: "brownout", JournalBoot: 91},
		Environment:    &ingest.BoardEnvironment{MCP9808C: &temp, PressurePa: &pressure},
		PressureSensor: "bmp384", Rails: &ingest.BoardRails{Channels: []ingest.BoardRail{{Channel: 1, CurrentAmps: &current, ShuntMicrovolts: &shunt}}},
		EEPROM: &ingest.BoardEEPROM{BoardUID: "private-serial"}, Firmware: "private-version",
	}}
	public := identity.Audience{Kind: identity.AudiencePublic}
	s.store.RecordPublicSensors(f)
	if got := s.observers(now, s.store, nil, public); len(got) != 0 {
		t.Fatalf("sensor report or silent profile created a public row: %+v", got)
	}
	sources := []config.Source{{Name: "station"}, {Name: "profileless"}}
	got := s.observers(now, s.store, sources, public)
	if len(got) != 2 || got[0].ReceiverModel != profile.ReceiverModel || got[0].CountryCode != "US" ||
		!got[0].SensorReporting || got[0].Sensors == nil || !got[0].Sensors.SampleTime.Equal(now) ||
		got[0].LastSeen != nil || got[1].Sensors != nil || got[1].CountryCode != "" {
		t.Fatalf("incorrect public projection: %+v", got)
	}
	want := map[string]float64{"MCP9808/temperature/°C": 0, "BMP384/pressure/hPa": 1013.25,
		"INA3221 CH1/current/mA": 250, "INA3221 CH1/shunt_voltage/µV": -360}
	if len(got[0].Sensors.Readings) != len(want) {
		t.Fatalf("unexpected readings: %+v", got[0].Sensors)
	}
	for _, r := range got[0].Sensors.Readings {
		key := r.Sensor + "/" + r.Quantity + "/" + r.Unit
		if v, ok := want[key]; !ok || r.Value != v {
			t.Fatalf("unexpected reading: %+v", r)
		}
		delete(want, key)
	}
	body, err := json.Marshal(got)
	if err != nil || strings.Contains(string(body), "private-") || strings.Contains(string(body), `"board"`) || strings.Contains(string(body), "brownout") || strings.Contains(string(body), "journal_boot") {
		t.Fatalf("private details in public readings: %s (%v)", body, err)
	}
	// A network-only report and an out-of-order sensor sample neither erase nor refresh the reading.
	f.Recv, f.Details = now.Add(time.Minute), &ingest.ObserverDetails{Network: &ingest.BoardNetwork{}}
	s.store.RecordPublicSensors(f)
	f.Recv, f.Details = now.Add(-time.Minute), &ingest.ObserverDetails{Environment: &ingest.BoardEnvironment{}}
	s.store.RecordPublicSensors(f)
	if _, sample := s.store.PublicStation("station", now.Add(time.Minute)); sample == nil || !sample.SampleTime.Equal(now) {
		t.Fatal("unrelated report replaced the sensor sample")
	}
	if _, sample := s.store.PublicStation("station", now.Add(12*time.Minute)); sample != nil {
		t.Fatal("published a stale sensor sample")
	}
	s.store.Reset()
	f.Recv, f.Details = now, &ingest.ObserverDetails{Environment: &ingest.BoardEnvironment{MCP9808C: &temp}}
	for _, mode := range []identity.AggregateUse{identity.AggregatePrivate, identity.AggregatePublicAnonymous} {
		f.Observer.Publication.AggregateUse = mode
		s.store.RecordPublicSensors(f)
	}
	f.Observer = ctx
	f.Observer.ObserverID = "other"
	s.store.RecordPublicSensors(f)
	if _, sample := s.store.PublicStation("station", now); sample != nil {
		t.Fatal("withdrawn or private sample in the public view")
	}
}
