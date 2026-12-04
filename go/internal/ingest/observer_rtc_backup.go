package ingest

import "encoding/binary"

// BoardRTCBackup is what a board's RTC has shown of its backup supply (tag 27). No board
// can measure its cell, so this is the evidence there is: the latest loss of main power
// the RTC gave any about.
type BoardRTCBackup struct {
	// State is "unproven" (no loss has shown anything either way), "proven" (the clock
	// counted through a loss, which only an MCP79412 records) or "lost" (the clock came
	// back from a loss without its time: no cell, a spent one or an open holder).
	State string `json:"state"`
	// PowerDown and PowerUp bound the loss that proved the backup, in Unix seconds on
	// whole minutes of the RTC's own calendar. Both are null unless State is "proven".
	PowerDown *uint64 `json:"power_down_unix_seconds"`
	PowerUp   *uint64 `json:"power_up_unix_seconds"`
}

// The states of BoardRTCBackup.State.
const (
	RTCBackupUnproven = "unproven"
	RTCBackupProven   = "proven"
	RTCBackupLost     = "lost"
)

// rtcBackupProofSeconds is the shortest loss that proves a backup: the part's stamps hold
// no seconds, so two minutes apart is more than 60 s counted (esp32/docs/RTC-SERVICE.md).
const rtcBackupProofSeconds = 120

// decodeRTCBackup reads tag 27 (18 bytes): version 1, the state, then the two bounds of the
// proving loss, which are zero on the wire unless the backup is proven. The bounds are
// validated calendars (2000 to 2099) on whole minutes, at least the proof's length apart.
func decodeRTCBackup(v []byte) (*BoardRTCBackup, error) {
	if len(v) != 18 || v[0] != 1 || v[1] < 1 || v[1] > 3 {
		return nil, ErrBadTelemetry
	}
	b := &BoardRTCBackup{State: []string{RTCBackupUnproven, RTCBackupProven, RTCBackupLost}[v[1]-1]}
	down, up := binary.BigEndian.Uint64(v[2:]), binary.BigEndian.Uint64(v[10:])
	if b.State != RTCBackupProven {
		if down != 0 || up != 0 {
			return nil, ErrBadTelemetry
		}
		return b, nil
	}
	if down < 946684800 || up >= 4102444800 || down%60 != 0 || up%60 != 0 || down > up || up-down < rtcBackupProofSeconds {
		return nil, ErrBadTelemetry
	}
	b.PowerDown, b.PowerUp = &down, &up
	return b, nil
}
