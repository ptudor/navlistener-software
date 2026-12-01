package state

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/ingest"
)

// Profiles are read-only after startup. Samples share rfMu and the audience reset.
type publicStationStore struct {
	profiles map[string]config.PublicStation
	samples  map[string]*PublicSensorSample
}

type PublicSensorSample struct {
	SampleTime time.Time       `json:"sample_time"`
	Readings   []SensorReading `json:"readings"`
}

type SensorReading struct {
	Sensor   string  `json:"sensor"`
	Quantity string  `json:"quantity"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit"`
}

// ConfigurePublicStations is called on the public projection before the decoder starts.
func (s *Store) ConfigurePublicStations(profiles map[string]config.PublicStation) {
	s.publicStations = publicStationStore{profiles: maps.Clone(profiles), samples: make(map[string]*PublicSensorSample)}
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

// Only measured environmental and electrical quantities cross the publication boundary.
// Model names derived from a manifest are selected from known parts.
func sensorReadings(d *ingest.ObserverDetails) []SensorReading {
	var rows []SensorReading
	add := func(sensor, quantity, unit string, v *float64) {
		if v != nil && finite(*v) {
			rows = append(rows, SensorReading{sensor, quantity, *v, unit})
		}
	}
	pressure := func(sensor string, pa *uint32) {
		if pa != nil {
			rows = append(rows, SensorReading{sensor, "pressure", float64(*pa) / 100, "hPa"})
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
			sensor := fmt.Sprintf("INA3221 CH%d", rail.Channel)
			add(sensor, "bus_voltage", "V", rail.BusVolts)
			if rail.CurrentAmps != nil {
				ma := *rail.CurrentAmps * 1000
				add(sensor, "current", "mA", &ma)
			}
			if rail.ShuntMicrovolts != nil {
				rows = append(rows, SensorReading{sensor, "shunt_voltage", float64(*rail.ShuntMicrovolts), "µV"})
			}
		}
	}
	return rows
}
