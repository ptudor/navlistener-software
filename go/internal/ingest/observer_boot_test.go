package ingest

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBoardBoot(t *testing.T) {
	// Same suffix as the firmware encoder test. The sequence exceeds 2^53.
	tail := []byte{31, 0, 11, 1, 6, 3, 1, 2, 3, 4, 5, 6, 7, 8}
	golden := observerGolden(t)
	parse := func(extension []byte) *BoardBoot {
		t.Helper()
		d, err := decodeObserverDetails(append(golden, extension...))
		if err != nil || d.Firmware != "test-v1" {
			t.Fatalf("lost the rest of the board report: %v", err)
		}
		return d.Boot
	}
	b := parse(tail)
	if b == nil || b.JournalBoot != 0x0102030405060708 || b.ResetReason != "task_watchdog" || b.ResetCode != 6 || b.FaultStreak == nil || *b.FaultStreak != 3 {
		t.Fatalf("boot = %+v", b)
	}
	out, err := json.Marshal(b)
	if err != nil || !strings.Contains(string(out), `"journal_boot":"72623859790382856"`) {
		t.Fatalf("lossy sequence: %s", out)
	}
	if parse(nil) != nil || parse([]byte{31, 0, 1, 1}) != nil {
		t.Fatal("absent or short extension")
	}
	if _, err := decodeObserverDetails(append(golden, append(tail, tail...)...)); err == nil {
		t.Fatal("duplicate boot tag")
	}
	tail[3] = 2
	if parse(tail) != nil {
		t.Fatal("future version")
	}
	tail[3] = 1
	tail[4] = 9
	if parse(tail) != nil {
		t.Fatal("faults attributed to brownout")
	}
	clear(tail[6:])
	if parse(tail) != nil {
		t.Fatal("streak without journal")
	}
	tail[5] = 0
	b = parse(tail)
	if b == nil || b.ResetReason != "brownout" || b.FaultStreak != nil {
		t.Fatal("unavailable journal")
	}
	out, _ = json.Marshal(b)
	if strings.Contains(string(out), "journal_boot") || !strings.Contains(string(out), `"fault_streak":null`) {
		t.Fatalf("absent evidence: %s", out)
	}
	tail[13] = 1
	for code, reason := range map[byte]string{1: "power_on", 3: "software", 4: "panic", 5: "interrupt_watchdog", 7: "watchdog", 14: "power_glitch", 15: "cpu_lockup", 255: "unknown"} {
		tail[4], tail[5] = code, 0
		if code == 4 || code == 5 || code == 7 || code == 15 {
			if parse(tail) != nil {
				t.Fatal("zero committed fault count")
			}
			tail[5] = 1
		}
		if b := parse(tail); b == nil || b.ResetCode != code || b.ResetReason != reason {
			t.Fatalf("code %d: %+v", code, b)
		}
	}
}
