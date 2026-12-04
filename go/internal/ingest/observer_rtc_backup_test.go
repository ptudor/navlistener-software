package ingest

import (
	"encoding/binary"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// The RTC-backup fixture is the RTC-temperature fixture followed by tag 27, built from the
// documented layout (docs/OBSERVER-TELEMETRY.md) and shared with the C encoder test: a
// backup proven by the power loss of 2026-11-21 23:17 to 23:22 UTC.
func observerRTCBackupGolden(t testing.TB) []byte {
	t.Helper()
	text, err := os.ReadFile("../../../testdata/observer_details_rtc_backup_v1.hex")
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const rtcBackupBody = rtcTemperatureBody + 5 + 3

func TestObserverDetailsRTCBackupGolden(t *testing.T) {
	b := observerRTCBackupGolden(t)
	if len(b) != rtcBackupBody+18 {
		t.Fatalf("fixture length %d", len(b))
	}
	d, err := decodeObserverDetails(b)
	if err != nil {
		t.Fatal(err)
	}
	if d.RTC == nil || d.RTCTemperature == nil {
		t.Fatalf("earlier components: %+v", d)
	}
	k := d.RTCBackup
	if k == nil || k.State != RTCBackupProven || k.PowerDown == nil || k.PowerUp == nil ||
		*k.PowerDown != 1795303020 || *k.PowerUp != 1795303320 {
		t.Fatalf("RTC backup: %+v", k)
	}
	// Without tag 27, as from earlier firmware or a board with no RTC, the component is absent.
	if d, err := decodeObserverDetails(observerRTCTemperatureGolden(t)); err != nil || d.RTCBackup != nil {
		t.Fatalf("RTC-temperature fixture: %v %+v", err, d)
	}
}

func TestObserverDetailsRTCBackupStates(t *testing.T) {
	good := observerRTCBackupGolden(t)
	for state, want := range map[byte]string{1: RTCBackupUnproven, 3: RTCBackupLost} {
		b := append([]byte(nil), good...)
		b[rtcBackupBody+1] = state
		clear(b[rtcBackupBody+2:])
		d, err := decodeObserverDetails(b)
		if err != nil {
			t.Fatalf("state %d: %v", state, err)
		}
		if k := d.RTCBackup; k == nil || k.State != want || k.PowerDown != nil || k.PowerUp != nil {
			t.Fatalf("state %d: %+v", state, k)
		}
	}
	// The shortest loss that proves anything: stamps two minutes apart.
	b := append([]byte(nil), good...)
	binary.BigEndian.PutUint64(b[rtcBackupBody+10:], 1795303020+120)
	if d, err := decodeObserverDetails(b); err != nil || *d.RTCBackup.PowerUp != 1795303140 {
		t.Fatalf("a two-minute loss: %v", err)
	}
}

func TestObserverDetailsRTCBackupValidation(t *testing.T) {
	good := observerRTCBackupGolden(t)
	change := func(why string, edit func(b []byte)) {
		t.Helper()
		b := append([]byte(nil), good...)
		edit(b)
		if _, err := decodeObserverDetails(b); err == nil {
			t.Fatalf("accepted %s", why)
		}
	}
	change("a version", func(b []byte) { b[rtcBackupBody] = 2 })
	change("no state", func(b []byte) { b[rtcBackupBody+1] = 0 })
	change("a state past lost", func(b []byte) { b[rtcBackupBody+1] = 4 })
	// A loss rides only with a proof, and a proof needs its loss.
	change("a loss on an unproven backup", func(b []byte) { b[rtcBackupBody+1] = 1 })
	change("a loss on a lost backup", func(b []byte) { b[rtcBackupBody+1] = 3 })
	change("a proof without its loss", func(b []byte) { clear(b[rtcBackupBody+2:]) })
	put := func(offset int, value uint64) func(b []byte) {
		return func(b []byte) { binary.BigEndian.PutUint64(b[rtcBackupBody+offset:], value) }
	}
	change("a loss that ends before it begins", put(10, 1795303020-60))
	change("a loss of one stamp minute, which proves nothing", put(10, 1795303020+60))
	change("a loss that begins off a whole minute", put(2, 1795303021))
	change("a loss that ends off a whole minute", put(10, 1795303321))
	change("a loss before 2000", put(2, 946684800-60))
	change("a start minute near the wire maximum", put(2, ^uint64(0)/60*60))
	change("a loss that ends after 2099", put(10, 4102444800))
	// The tag's length is fixed.
	short := append(append([]byte(nil), good[:rtcBackupBody-3]...), 27, 0, 17)
	short = append(short, good[rtcBackupBody:rtcBackupBody+17]...)
	if _, err := decodeObserverDetails(short); err == nil {
		t.Fatal("accepted a short tag 27")
	}
	// A repeated tag is refused like any other.
	twice := append(append([]byte(nil), good...), good[rtcBackupBody-3:]...)
	if _, err := decodeObserverDetails(twice); err == nil {
		t.Fatal("accepted tag 27 twice")
	}
}
