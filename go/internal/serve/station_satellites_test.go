package serve

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
)

// The observers row carries how many satellites a station hears and its daily
// peak, and omits the field for a station that has heard none.
func TestObserversReportSatellitesHeard(t *testing.T) {
	// A synthetic CRC-valid GPSRawCA block for G05 that the receiver marked as passing parity.
	block, err := hex.DecodeString("2440ce55b10f3c0000000000000005010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	s := testServer(nil)
	now := time.Now()
	page, err := ingest.RestoreSBF(int(binary.LittleEndian.Uint16(block[4:6])), block[8:], block[:8])
	if err != nil {
		t.Fatal(err)
	}
	page.Source, page.Recv, page.RecvLocal, page.RecvStamped = "mosaic", now, now, true
	s.store.Apply(page)
	s.store.Apply(&ingest.RawFrame{Source: "board-only", Recv: now, Details: &ingest.ObserverDetails{Environment: &ingest.BoardEnvironment{}}})
	s.store.SampleStationSatellites(now)

	rows := s.observers(now, s.store, nil, identity.Audience{Kind: identity.AudienceOperator})
	found := map[string]observer{}
	for _, row := range rows {
		found[row.ID] = row
	}
	heard := found["mosaic"].Satellites
	if heard == nil || heard.Heard != 1 || heard.Peak != 1 {
		t.Fatalf("station hearing G05: %+v", found["mosaic"])
	}
	if found["board-only"].Satellites != nil {
		t.Fatalf("a station with no navigation data reports satellites: %+v", found["board-only"])
	}
	data, err := json.Marshal(rows)
	if err != nil || strings.Count(string(data), `"satellites":{"heard":1,"peak":1,"peak_window_s":0}`) != 1 {
		t.Fatalf("observers JSON: %s (%v)", data, err)
	}
	// Two minutes later nothing is fresh, and the day's peak is still shown.
	later := now.Add(2 * time.Minute)
	s.store.SampleStationSatellites(later)
	for _, row := range s.observers(later, s.store, nil, identity.Audience{Kind: identity.AudienceOperator}) {
		if row.ID == "mosaic" && (row.Satellites == nil || row.Satellites.Heard != 0 || row.Satellites.Peak != 1 || row.Satellites.PeakWindowS != 120) {
			t.Fatalf("after two silent minutes: %+v", row.Satellites)
		}
	}
}
