package state

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
)

// Profiles and configuredMetadata are read-only after startup. Live metadata,
// samples and reception snapshots share rfMu and the audience reset.
type publicStationStore struct {
	locations          map[string]stationArea
	profiles           map[string]config.PublicStation
	configuredMetadata map[string]identity.StationMetadata
	metadata           map[string]identity.StationMetadata
	samples            map[string]*PublicSensorSample
	clients            map[string]publicClientSample
	receptions         map[string]stationReception
	sbf                map[string]sbfPair
}

type PublicSensorSample struct {
	SampleTime time.Time       `json:"sample_time"`
	Readings   []SensorReading `json:"readings"`
}

type publicClientSample struct {
	session            string
	sequence, uptimeMS uint64
	firmware           string
	trust              identity.HardwareTrust
	at                 time.Time
}

// The portable release version and build number distinguish devices running
// different releases. Free-form labels and source revision suffixes stay private.
var publicFirmware = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+)(\+[0-9]+)?(?:\.[0-9a-f]{7}(?:-dirty)?)?$`)

func (s *Store) recordClientLocked(f *ingest.RawFrame, trust identity.HardwareTrust) {
	stamp := f.ObservationTime()
	if stamp.IsZero() {
		return
	}
	last := s.publicStations.clients[f.Source]
	if stamp.Before(last.at) || (last.session == f.Session && !last.at.IsZero() &&
		((f.HasSeq && f.Seq <= last.sequence) || f.Details.UptimeMS < last.uptimeMS)) {
		return
	}
	if last.session != f.Session {
		last.firmware = ""
	}
	if f.Details.Firmware != "" {
		last.firmware = ""
		if m := publicFirmware.FindStringSubmatch(f.Details.Firmware); m != nil {
			last.firmware = m[1] + m[2]
		}
	}
	last.session, last.sequence, last.uptimeMS, last.at = f.Session, f.Seq, f.Details.UptimeMS, stamp
	last.trust = trust
	s.publicStations.clients[f.Source] = last
}

type PublicClientStatus struct {
	Firmware string
	UptimeS  uint64
	Trust    identity.HardwareTrust
}

// PublicClients returns recent board reports admitted for public client status.
// Uptime is measured on the board and stops advancing when it disconnects.
func (s *Store) PublicClients(now time.Time) map[string]PublicClientStatus {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := make(map[string]PublicClientStatus, len(s.publicStations.clients))
	for id, last := range s.publicStations.clients {
		tier := s.publicStations.metadata[id]
		if s.publicStations.profiles[id].ClientStatus && (tier == identity.MetadataCoarse || tier == identity.MetadataFull) &&
			!last.at.After(now) && now.Sub(last.at) <= 11*time.Minute {
			out[id] = PublicClientStatus{Firmware: last.firmware, UptimeS: last.uptimeMS / 1000, Trust: last.trust}
		}
	}
	return out
}

type SensorReading struct {
	Sensor   string  `json:"sensor"`
	Quantity string  `json:"quantity"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit"`
	Channel  int     `json:"channel,omitempty"`
	Rail     string  `json:"rail,omitempty"`
}

// ConfigurePublicStations is called on the public projection before the decoder starts.
func (s *Store) ConfigurePublicStations(profiles map[string]config.PublicStation) {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	s.publicStations.profiles = maps.Clone(profiles)
	s.publicStations.locations = make(map[string]stationArea)
	s.publicStations.samples = make(map[string]*PublicSensorSample)
	s.publicStations.clients = make(map[string]publicClientSample)
	s.publicStations.receptions = make(map[string]stationReception)
	s.publicStations.sbf = nil
	if s.publicStations.metadata == nil {
		s.publicStations.metadata = make(map[string]identity.StationMetadata)
	}
}

// ConfigurePublicStationMetadata installs the receipt-independent presentation
// tier of configured dial sources. Push observers record the same server-resolved
// policy from each admitted receipt in RecordPublicStation. Neither path creates
// an observer row by itself.
func (s *Store) ConfigurePublicStationMetadata(sources []config.Source) {
	configured := make(map[string]identity.StationMetadata)
	for _, source := range sources {
		c, err := source.ObserverContext.Normalize()
		if err == nil && c.PublicAttributed() {
			configured[c.ObserverID] = c.Publication.StationMetadata
		}
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	s.publicStations.configuredMetadata = configured
	s.publicStations.metadata = maps.Clone(configured)
}

// PublicStationPosition is the position permitted on one public observer row.
// Coarse is a display precision, not an anonymity promise: per-SV geometry is
// inherently location-equivalent (docs/GROUPS-AND-FEDERATION.md §3).
type PublicStationPosition struct {
	Source       string
	LatDeg       float64
	LonDeg       float64
	HeightM      *float64
	PrecisionDeg *float64
}

// PublicStationPosition returns only the coordinates allowed for this audience.
func (s *Store) PublicStationPosition(id string, now time.Time) (PublicStationPosition, bool) {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	tier := s.publicStations.metadata[id]
	if s.integrityCfg == nil || (tier != identity.MetadataCoarse && tier != identity.MetadataFull) {
		return PublicStationPosition{}, false
	}
	profile := s.integrityCfg.stations[id]
	if profile.Position == nil {
		a := s.publicStations.locations[id]
		if !s.publicStations.profiles[id].DerivedLocation || a.confirmed.IsZero() || now.Before(a.confirmed) || now.Sub(a.confirmed) > areaMaxAge {
			return PublicStationPosition{}, false
		}
		precision := 0.1
		return PublicStationPosition{Source: "derived", LatDeg: a.cell.lat, LonDeg: a.cell.lon, PrecisionDeg: &precision}, true
	}
	p := profile.Position
	source := "surveyed"
	if profile.Reference != nil && profile.Reference.Source == "receiver_survey" {
		source = "derived"
	}
	if tier == identity.MetadataCoarse || source == "derived" {
		precision := 0.1
		return PublicStationPosition{Source: source, LatDeg: roundCoordinate(p.LatDeg, precision), LonDeg: roundCoordinate(p.LonDeg, precision), PrecisionDeg: &precision}, true
	}
	height := p.HeightM
	return PublicStationPosition{Source: source, LatDeg: p.LatDeg, LonDeg: p.LonDeg, HeightM: &height}, true
}

func roundCoordinate(v, precision float64) float64 {
	v = math.Round(v*(1/precision)) / (1 / precision)
	if v == 0 { // avoid serializing a surprising negative zero near the equator/meridian
		return 0
	}
	return v
}

// resetPublicStationsLocked drops receipt-derived public presentation state at
// an audience policy boundary while retaining process configuration. rfMu is held.
func (s *Store) resetPublicStationsLocked() {
	clear(s.publicStations.locations)
	clear(s.publicStations.samples)
	clear(s.publicStations.clients)
	clear(s.publicStations.receptions)
	clear(s.publicStations.sbf)
	s.publicStations.metadata = maps.Clone(s.publicStations.configuredMetadata)
}

// RecordPublicSensors receives live, admitted frames after the same replay and
// revocation fences as public navigation. No private board snapshot enters this view.
func (s *Store) RecordPublicSensors(f *ingest.RawFrame) {
	d := f.Details
	if d == nil || !s.publicStations.profiles[f.Source].Sensors {
		return
	}
	c, err := f.Observer.Normalize()
	if err != nil || c.ObserverID != f.Source || !c.PublicAttributed() {
		return
	}
	if d.Environment == nil && d.Rails == nil && d.Regulator == nil && d.Barometer == nil && d.RTCTemperature == nil &&
		d.SHT3x == nil && d.HIH8121 == nil && d.Thermocouple == nil {
		return // independently paced timing and network reports do not renew a sensor reading
	}
	stamp := f.ObservationTime()
	if stamp.IsZero() {
		return
	}
	sample := &PublicSensorSample{SampleTime: stamp, Readings: sensorReadings(d)}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if last := s.publicStations.samples[f.Source]; last == nil || stamp.After(last.SampleTime) {
		s.publicStations.samples[f.Source] = sample
	}
}

// PublicStation decorates a row already admitted to the public observer feed.
// Profiles and samples cannot create a station or change its GNSS last-seen time.
func (s *Store) PublicStation(id string, now time.Time) (config.PublicStation, *PublicSensorSample) {
	p := s.publicStations.profiles[id]
	if !p.Sensors {
		return p, nil
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	last := s.publicStations.samples[id]
	if last == nil || len(last.Readings) == 0 || last.SampleTime.After(now) || now.Sub(last.SampleTime) > 11*time.Minute {
		return p, nil
	}
	return p, last
}

// The X20 and mosaic P3 share the same tag 16 channel order. Keep the
// channel number alone for boards with a different shunt layout.
func railSensor(channels []ingest.BoardRail, channel int) (name, rail string) {
	if len(channels) == 3 && channels[0].ShuntMilliohms == 20 &&
		channels[1].ShuntMilliohms == 50 && channels[2].ShuntMilliohms == 20 {
		switch channel {
		case 1:
			return "INA3221 CH1 (5 V input)", "+5V"
		case 2:
			return "INA3221 CH2 (GNSS + antenna)", "3V3_GNSS"
		case 3:
			return "INA3221 CH3 (ESP32 + panel logic)", "3V3_SYS"
		}
	}
	return fmt.Sprintf("INA3221 CH%d", channel), ""
}

// Only measured environmental and electrical quantities cross the publication boundary.
// Model names derived from a manifest are selected from known parts.
func sensorReadings(d *ingest.ObserverDetails) []SensorReading {
	var rows []SensorReading
	add := func(sensor, quantity, unit string, v *float64) {
		if v != nil && finite(*v) {
			rows = append(rows, SensorReading{Sensor: sensor, Quantity: quantity, Value: *v, Unit: unit})
		}
	}
	pressure := func(sensor string, pa *uint32) {
		if pa != nil {
			rows = append(rows, SensorReading{Sensor: sensor, Quantity: "pressure", Value: float64(*pa) / 100, Unit: "hPa"})
		}
	}
	if e := d.Environment; e != nil {
		humidity, barometer := "HDC", "BMP"
		switch d.HumiditySensor {
		case "hdc2080", "hdc2022":
			humidity = strings.ToUpper(d.HumiditySensor)
		}
		switch d.PressureSensor {
		case "bmp388", "bmp384", "bmp580", "bmp581":
			barometer = strings.ToUpper(d.PressureSensor)
		}
		add("MCP9808", "temperature", "°C", e.MCP9808C)
		add(humidity, "temperature", "°C", e.HDC2080C)
		add(humidity, "humidity", "%", e.HumidityPercent)
		add(barometer, "temperature", "°C", e.BMP3C)
		pressure(barometer, e.PressurePa)
	}
	if b := d.Barometer; b != nil {
		add("MS5607", "temperature", "°C", b.TemperatureC)
		pressure("MS5607", b.PressurePa)
	}
	for _, part := range []struct {
		name string
		data *ingest.BoardExtraHumidity
	}{{"SHT3x", d.SHT3x}, {"HIH8121", d.HIH8121}} {
		if part.data != nil {
			add(part.name, "temperature", "°C", part.data.TemperatureC)
			add(part.name, "humidity", "%", part.data.HumidityPercent)
		}
	}
	if t := d.Thermocouple; t != nil {
		add("MAX31856", "thermocouple", "°C", t.ThermocoupleC)
		add("MAX31856", "cold_junction", "°C", t.ColdJunctionC)
	}
	if t := d.RTCTemperature; t != nil {
		add("RTC", "temperature", "°C", t.TemperatureC)
	}
	if r := d.Regulator; r != nil {
		add("MCP9808", "regulator_temperature", "°C", r.SpreaderC)
		add("MCP9808", "regulator_peak", "°C", r.PeakC)
	}
	if rails := d.Rails; rails != nil {
		for _, rail := range rails.Channels {
			name, id := railSensor(rails.Channels, rail.Channel)
			addRail := func(quantity, unit string, value float64) {
				if finite(value) {
					rows = append(rows, SensorReading{Sensor: name, Channel: rail.Channel, Rail: id,
						Quantity: quantity, Unit: unit, Value: value})
				}
			}
			if rail.BusVolts != nil {
				addRail("bus_voltage", "V", *rail.BusVolts)
			}
			if rail.CurrentAmps != nil {
				addRail("current", "mA", *rail.CurrentAmps*1000)
			}
			if rail.ShuntMicrovolts != nil {
				addRail("shunt_voltage", "µV", float64(*rail.ShuntMicrovolts))
			}
		}
	}
	return rows
}
