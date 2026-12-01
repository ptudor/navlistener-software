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
	// A GPSRawCA block as a mosaic-G5 sent it: subframe 1 of G20, which passed the
	// receiver's parity check and passes the collector's.
	block, err := hex.DecodeString("24405512b10f3c0060911d0f8f091401000000121b8fc1228f49a314f200f418f941201dd364472a73ceca2b4e7c61333dd2cf1e9e0900004833c40a")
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
		t.Fatalf("station hearing G20: %+v", found["mosaic"])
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
