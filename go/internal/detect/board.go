package detect

import (
	"fmt"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/state"
)

// TickBoards advances the board-health classifier over each station's latest board
// report (state.FeedBoardHealth): hardware faults that no GNSS input shows. Board
// reports are private, so these events exist only in audiences that receive them.
//
// rtc_backup is "lost" while the station's RTC says its backup supply did not carry the
// clock through the latest loss of main power it has evidence about, and "ok" otherwise.
// No board can measure its cell: the firmware judges it by what a power loss showed
// (esp32/docs/RTC-SERVICE.md), so the event follows a power loss and stands until later
// evidence answers it. A station whose board reports have stopped, or whose firmware
// does not report the verdict, holds its machine.
func (d *Detector) TickBoards(now time.Time, boards map[string]state.StationBoardHealth) []Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.run(now, familyStationBoard, func(emit emitFunc) {
		for id, board := range boards {
			d.detectBoard(id, board, emit)
		}
	})
}

func (d *Detector) detectBoard(id string, board state.StationBoardHealth, emit emitFunc) {
	detectBootLoop(id, board, emit)
	backup := board.RTCBackup
	if backup == nil {
		return
	}
	band, sev := "ok", SevInfo
	if backup.State == ingest.RTCBackupLost {
		band, sev = "lost", SevWarning
	}
	emit(id, "rtc_backup", band, func(old string) Event {
		params := map[string]any{"station": id, "backup": backup.State}
		var detail string
		switch {
		case backup.State == ingest.RTCBackupLost:
			detail = "the clock did not keep its time through a loss of main power: no cell, a spent one or an open holder"
		case backup.State == ingest.RTCBackupProven && backup.PowerDown != nil && backup.PowerUp != nil:
			params["power_down"], params["power_up"] = *backup.PowerDown, *backup.PowerUp
			detail = "proven by the power loss of " + powerLossText(*backup.PowerDown, *backup.PowerUp)
		default:
			detail = "the recorded loss no longer stands; not yet proven by a power loss"
		}
		return Event{
			Type: "rtc_backup", OldValue: old, NewValue: band, Severity: sev,
			Message: fmt.Sprintf("station %s RTC backup %s (%s)", id, band, detail),
			Params:  params,
		}
	})
}

// powerLossText words a loss of main power as the firmware logs it: "2026-11-21 23:17 to
// 23:22 UTC", with the second date written when it differs.
func powerLossText(down, up uint64) string {
	from, to := time.Unix(int64(down), 0).UTC(), time.Unix(int64(up), 0).UTC()
	until := to.Format("15:04")
	if from.Format(time.DateOnly) != to.Format(time.DateOnly) {
		until = to.Format("2006-01-02 15:04")
	}
	return from.Format("2006-01-02 15:04") + " to " + until + " UTC"
}

// A streak spans offline boots, so a single reconnect cannot inflate it.
// Only a new report showing sustained uptime can clear a suspected loop.
// Neither passage of collector time nor another short boot proves recovery.
func detectBootLoop(id string, board state.StationBoardHealth, emit emitFunc) {
	b := board.Boot
	if b == nil || board.Session == "" || b.FaultStreak == nil {
		return
	}
	band, severity := "ok", SevInfo
	if board.UptimeMS < 300_000 {
		if *b.FaultStreak < 3 {
			return
		}
		band, severity = "suspected", SevWarning
	}
	emit(id, "boot_loop", band, func(old string) Event {
		message := fmt.Sprintf("station %s reached five minutes of uptime", id)
		if band == "suspected" {
			message = fmt.Sprintf("station %s possible boot loop after %d fault resets, latest %s", id, *b.FaultStreak, b.ResetReason)
		}
		return Event{
			Type: "boot_loop", OldValue: old, NewValue: band, Severity: severity, Message: message,
			Params: map[string]any{"station": id, "boot_id": board.Session, "reset_reason": b.ResetReason,
				"journal_boot": fmt.Sprint(b.JournalBoot), "fault_streak": *b.FaultStreak, "uptime_ms": board.UptimeMS},
		}
	})
}
