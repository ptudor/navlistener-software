package state

import (
	"slices"
	"testing"

	"github.com/ptudor/navlistener/internal/ingest"
)

func TestSensorReadingsRailNames(t *testing.T) {
	input, gnss, system := 5.008, 3.296, 3.304
	current, shunt := -0.2, int32(-4000)
	rails := &ingest.BoardRails{Channels: []ingest.BoardRail{
		{Channel: 1, ShuntMilliohms: 20, BusVolts: &input},
		{Channel: 2, ShuntMilliohms: 50, BusVolts: &gnss},
		{Channel: 3, ShuntMilliohms: 20, BusVolts: &system, CurrentAmps: &current, ShuntMicrovolts: &shunt},
	}}
	details := &ingest.ObserverDetails{Rails: rails}
	want := []SensorReading{
		{"INA3221 CH1 (5 V input)", "bus_voltage", 5.008, "V", 1, "+5V"},
		{"INA3221 CH2 (GNSS + antenna)", "bus_voltage", 3.296, "V", 2, "3V3_GNSS"},
		{"INA3221 CH3 (ESP32 + panel logic)", "bus_voltage", 3.304, "V", 3, "3V3_SYS"},
		{"INA3221 CH3 (ESP32 + panel logic)", "current", -200, "mA", 3, "3V3_SYS"},
		{"INA3221 CH3 (ESP32 + panel logic)", "shunt_voltage", -4000, "µV", 3, "3V3_SYS"},
	}
	if got := sensorReadings(details); !slices.Equal(got, want) {
		t.Fatalf("X20 and P3 readings = %+v, want %+v", got, want)
	}

	// A missing measurement must not shift the labels on the remaining channels.
	rails.Channels[0].BusVolts = nil
	if got := sensorReadings(details); !slices.Equal(got, want[1:]) {
		t.Fatalf("readings without CH1 = %+v", got)
	}

	// Other shunt layouts have no known rail assignments.
	rails.Channels[0].ShuntMilliohms = 0
	got := sensorReadings(details)
	if len(got) != 4 || got[0].Sensor != "INA3221 CH2" || got[1].Sensor != "INA3221 CH3" {
		t.Fatalf("unrecognized layout = %+v", got)
	}
	for _, r := range got {
		if r.Rail != "" || r.Channel == 0 {
			t.Fatalf("unexpected channel or rail on unknown layout: %+v", r)
		}
	}
}
