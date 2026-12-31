package detect

import (
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/state"
)

// backup is one station's board report with its RTC's verdict on its backup supply.
func backup(id, verdict string) map[string]state.StationBoardHealth {
	k := &ingest.BoardRTCBackup{State: verdict}
	if verdict == ingest.RTCBackupProven {
		down, up := uint64(1795303020), uint64(1795303320)
		k.PowerDown, k.PowerUp = &down, &up
	}
	return map[string]state.StationBoardHealth{id: {RTCBackup: k}}
}

// TestRTCBackupLostRaisesAndProofClears: a station whose RTC comes back from a power loss
// without its time raises rtc_backup once the report has stood for the debounce, and a
// later loss that the clock counts through clears it, saying what proved the backup.
func TestRTCBackupLostRaisesAndProofClears(t *testing.T) {
	d := New(0)
	t0 := time.Unix(1_800_000_000, 0)
	if evs := d.TickBoards(t0, backup("s", ingest.RTCBackupUnproven)); len(evs) != 0 {
		t.Fatalf("a first unproven report raised: %+v", evs)
	}
	lost := backup("s", ingest.RTCBackupLost)
	if evs := d.TickBoards(t0.Add(15*time.Second), lost); len(evs) != 0 {
		t.Fatalf("confirmed before the debounce: %+v", evs)
	}
	evs := d.TickBoards(t0.Add(15*time.Second+DebounceDuration), lost)
	e, ok := find(evs, "rtc_backup")
	if !ok || e.NewValue != "lost" || e.OldValue != "ok" || e.Severity != SevWarning || e.SV != "s" {
		t.Fatalf("rtc_backup = %+v (ok=%v)", e, ok)
	}
	if e.Params["station"] != "s" || e.Params["backup"] != "lost" {
		t.Fatalf("params = %+v", e.Params)
	}
	if want := "station s RTC backup lost (the clock did not keep its time through a loss of main power: no cell, a spent one or an open holder)"; e.Message != want {
		t.Fatalf("message %q, want %q", e.Message, want)
	}
	// It stands for as long as the board says so, and raises once.
	if evs := d.TickBoards(t0.Add(time.Hour), lost); len(evs) != 0 {
		t.Fatalf("a standing loss raised again: %+v", evs)
	}
	proven := backup("s", ingest.RTCBackupProven)
	d.TickBoards(t0.Add(2*time.Hour), proven)
	evs = d.TickBoards(t0.Add(2*time.Hour+DebounceDuration), proven)
	e, ok = find(evs, "rtc_backup")
	if !ok || e.NewValue != "ok" || e.OldValue != "lost" || e.Severity != SevInfo {
		t.Fatalf("clear = %+v (ok=%v)", e, ok)
	}
	if e.Params["backup"] != "proven" || e.Params["power_down"] != uint64(1795303020) || e.Params["power_up"] != uint64(1795303320) {
		t.Fatalf("params = %+v", e.Params)
	}
	if want := "station s RTC backup ok (proven by the power loss of 2026-11-21 23:17 to 23:22 UTC)"; e.Message != want {
		t.Fatalf("message %q, want %q", e.Message, want)
	}
}

// TestRTCBackupLossAnsweredWithoutProof: a battery service, or a DS3231M that kept its
// calendar across a power-on, answers a loss without proving anything, and the clear says so.
func TestRTCBackupLossAnsweredWithoutProof(t *testing.T) {
	d := New(0)
	t0 := time.Unix(1_800_000_000, 0)
	d.TickBoards(t0, backup("s", ingest.RTCBackupProven))
	lost := backup("s", ingest.RTCBackupLost)
	d.TickBoards(t0.Add(time.Minute), lost)
	if _, ok := find(d.TickBoards(t0.Add(time.Minute+DebounceDuration), lost), "rtc_backup"); !ok {
		t.Fatal("a proof withdrawn for a loss did not raise")
	}
	unproven := backup("s", ingest.RTCBackupUnproven)
	d.TickBoards(t0.Add(time.Hour), unproven)
	e, ok := find(d.TickBoards(t0.Add(time.Hour+DebounceDuration), unproven), "rtc_backup")
	if !ok || e.NewValue != "ok" || e.Params["backup"] != "unproven" {
		t.Fatalf("clear = %+v (ok=%v)", e, ok)
	}
	if _, has := e.Params["power_down"]; has {
		t.Fatalf("a loss named with nothing proven: %+v", e.Params)
	}
	if want := "station s RTC backup ok (the recorded loss no longer stands; not yet proven by a power loss)"; e.Message != want {
		t.Fatalf("message %q, want %q", e.Message, want)
	}
}

// TestRTCBackupFirstSightings: a station first seen with a lost backup has nothing
// confirmed before it, so it earns its onset from "unknown"; one first seen proven or
// unproven is seeded quietly.
func TestRTCBackupFirstSightings(t *testing.T) {
	d := New(0)
	t0 := time.Unix(1_800_000_000, 0)
	lost := backup("new", ingest.RTCBackupLost)
	if evs := d.TickBoards(t0, lost); len(evs) != 0 {
		t.Fatalf("a first sighting confirmed at once: %+v", evs)
	}
	e, ok := find(d.TickBoards(t0.Add(DebounceDuration), lost), "rtc_backup")
	if !ok || e.NewValue != "lost" || e.OldValue != "unknown" || e.Severity != SevWarning {
		t.Fatalf("rtc_backup = %+v (ok=%v)", e, ok)
	}
	for _, good := range []string{ingest.RTCBackupProven, ingest.RTCBackupUnproven} {
		d := New(0)
		d.TickBoards(t0, backup("s", good))
		if evs := d.TickBoards(t0.Add(time.Hour), backup("s", good)); len(evs) != 0 {
			t.Fatalf("%s raised: %+v", good, evs)
		}
	}
}

// TestRTCBackupHoldsWithoutEvidence: a board whose firmware does not report the verdict,
// and one whose reports have stopped (it is then not listed at all), hold the machine: no
// report is not a recovery, and a loss reported for only part of the debounce is not
// confirmed across a long silence.
func TestRTCBackupHoldsWithoutEvidence(t *testing.T) {
	d := New(0)
	t0 := time.Unix(1_800_000_000, 0)
	lost := backup("s", ingest.RTCBackupLost)
	d.TickBoards(t0, backup("s", ingest.RTCBackupUnproven))
	d.TickBoards(t0.Add(15*time.Second), lost)
	d.TickBoards(t0.Add(15*time.Second+DebounceDuration), lost) // confirmed
	silent := map[string]state.StationBoardHealth{}
	unreported := map[string]state.StationBoardHealth{"s": {}}
	for i := 1; i <= 40; i++ {
		at := t0.Add(2*time.Minute + time.Duration(i)*15*time.Second)
		reports := silent
		if i%2 == 0 {
			reports = unreported
		}
		if evs := d.TickBoards(at, reports); len(evs) != 0 {
			t.Fatalf("an absent verdict changed the state: %+v", evs)
		}
	}
	// One report after the silence does not confirm a recovery by itself.
	if evs := d.TickBoards(t0.Add(time.Hour), backup("s", ingest.RTCBackupUnproven)); len(evs) != 0 {
		t.Fatalf("recovered on one report after a silence: %+v", evs)
	}
}

// TestPowerLossTextAcrossMidnight: the second date is written when it differs.
func TestPowerLossTextAcrossMidnight(t *testing.T) {
	down := uint64(time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC).Unix())
	up := uint64(time.Date(2027, 1, 1, 0, 2, 0, 0, time.UTC).Unix())
	if got, want := powerLossText(down, up), "2026-12-31 23:50 to 2027-01-01 00:02 UTC"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

func TestBootLoopNeedsFaultEvidenceAndObservedRecovery(t *testing.T) {
	d := New(0)
	now := time.Now()
	streak := uint8(3)
	b := state.StationBoardHealth{Session: "boot-3", UptimeMS: 5000, Boot: &ingest.BoardBoot{
		ResetReason: "panic", JournalBoot: 123, FaultStreak: &streak}}
	tick := func(n int, h state.StationBoardHealth) []Event {
		return d.TickBoards(now.Add(time.Duration(n)*DebounceDuration), map[string]state.StationBoardHealth{"roof": h})
	}
	if evs := tick(0, b); len(evs) != 0 {
		t.Fatalf("no debounce: %+v", evs)
	}
	e, ok := find(tick(1, b), "boot_loop")
	if !ok || e.NewValue != "suspected" || e.Severity != SevWarning || e.Params["boot_id"] != "boot-3" || e.Params["journal_boot"] != "123" {
		t.Fatalf("onset: %+v", e)
	}
	if evs := tick(2, b); len(evs) != 0 {
		t.Fatal("repeated alert")
	}
	for i := 3; i < 9; i++ {
		if evs := tick(i, state.StationBoardHealth{}); len(evs) != 0 {
			t.Fatal("missing evidence cleared the alarm")
		}
	}
	streak = 0
	b.Session = "boot-4"
	b.Boot.ResetReason = "power_on"
	b.UptimeMS = 299999
	for i := 9; i < 12; i++ {
		if evs := tick(i, b); len(evs) != 0 {
			t.Fatal("short boot cleared alarm")
		}
	}
	b.UptimeMS = 300000
	if evs := tick(12, b); len(evs) != 0 {
		t.Fatal("clear not debounced")
	}
	e, ok = find(tick(13, b), "boot_loop")
	if !ok || e.NewValue != "ok" || e.Severity != SevInfo || e.Params["boot_id"] != "boot-4" {
		t.Fatalf("recovery: %+v", e)
	}
	streak = 2
	b.Boot.ResetReason = "task_watchdog"
	b.UptimeMS = 1000
	for i := 14; i < 20; i++ {
		if evs := tick(i, b); len(evs) != 0 {
			t.Fatal("two faults or replay raised an alarm")
		}
	}
}
