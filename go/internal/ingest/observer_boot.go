package ingest

import "encoding/binary"

// BoardBoot is the ESP32's reset evidence (tag 31). The boot ID is the
// enclosing GNF1 session. Only a committed boot record supplies a streak.
type BoardBoot struct {
	ResetCode   uint8  `json:"reset_code"`
	ResetReason string `json:"reset_reason"`
	JournalBoot uint64 `json:"journal_boot,string,omitempty"`
	FaultStreak *uint8 `json:"fault_streak"`
}

// ESP-IDF esp_reset_reason_t, in wire order. Preserve unknown numeric codes.
var resetReasons = [...]string{
	"unknown", "power_on", "external", "software", "panic", "interrupt_watchdog",
	"task_watchdog", "watchdog", "deep_sleep", "brownout", "sdio", "usb", "jtag",
	"efuse", "power_glitch", "cpu_lockup",
}

func decodeBoardBoot(v []byte) *BoardBoot {
	if len(v) != 11 || v[0] != 1 {
		return nil
	}
	b := &BoardBoot{ResetCode: v[1], ResetReason: "unknown", JournalBoot: binary.BigEndian.Uint64(v[3:])}
	if int(b.ResetCode) < len(resetReasons) {
		b.ResetReason = resetReasons[b.ResetCode]
	}
	streak := v[2]
	if b.JournalBoot == 0 {
		if streak != 0 {
			return nil
		}
		return b
	}
	switch b.ResetReason {
	case "panic", "interrupt_watchdog", "task_watchdog", "watchdog", "cpu_lockup":
		if streak == 0 {
			return nil
		}
	default:
		if streak != 0 {
			return nil
		}
	}
	b.FaultStreak = &streak
	return b
}
