package state

import (
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
)

// boardReport is one full board report: it carries the environment, as every report with
// the RTC's verdict does.
func boardReport(source string, seq uint64, at time.Time, backup *ingest.BoardRTCBackup) *ingest.RawFrame {
	return &ingest.RawFrame{Source: source, Session: "boot-a", Seq: seq, HasSeq: true, Recv: at, RecvLocal: at,
		Details: &ingest.ObserverDetails{UptimeMS: seq * 60000, Reason: 2, Environment: &ingest.BoardEnvironment{},
			RTCBackup: backup}}
}

func TestFeedBoardHealthFollowsTheLatestReport(t *testing.T) {
	s := New(1)
	t0 := time.Unix(1_800_000_000, 0)
	// Firmware that does not report the verdict is listed with none.
	s.Apply(boardReport("old", 1, t0, nil))
	// The verdict is the latest full report's.
	s.Apply(boardReport("board", 1, t0, &ingest.BoardRTCBackup{State: ingest.RTCBackupUnproven}))
	s.Apply(boardReport("board", 2, t0.Add(time.Minute), &ingest.BoardRTCBackup{State: ingest.RTCBackupLost}))
	health := s.FeedBoardHealth(t0.Add(time.Minute))
	if h, ok := health["old"]; !ok || h.RTCBackup != nil {
		t.Fatalf("old firmware: %+v (listed=%v)", h, ok)
	}
	if h := health["board"]; h.RTCBackup == nil || h.RTCBackup.State != ingest.RTCBackupLost {
		t.Fatalf("board: %+v", h)
	}
	// A separately paced timing record does not replace the report that carries it.
	timing := boardReport("board", 3, t0.Add(2*time.Minute), nil)
	timing.Details = &ingest.ObserverDetails{UptimeMS: 180000, Reason: 4, Timing: &ingest.BoardTiming{}}
	s.Apply(timing)
	if h := s.FeedBoardHealth(t0.Add(2 * time.Minute))["board"]; h.RTCBackup == nil || h.RTCBackup.State != ingest.RTCBackupLost {
		t.Fatalf("after a timing record: %+v", h)
	}
	// The copy is the caller's: changing it does not reach the stored report.
	s.FeedBoardHealth(t0.Add(2 * time.Minute))["board"].RTCBackup.State = ingest.RTCBackupProven
	if h := s.FeedBoardHealth(t0.Add(2 * time.Minute))["board"]; h.RTCBackup.State != ingest.RTCBackupLost {
		t.Fatalf("the read model aliases stored state: %+v", h)
	}
	// A board whose reports have stopped is not listed: its classifier holds.
	if health := s.FeedBoardHealth(t0.Add(time.Minute + boardStaleAfter)); len(health) != 1 {
		t.Fatalf("at the staleness bound: %+v", health)
	}
	if health := s.FeedBoardHealth(t0.Add(time.Minute + boardStaleAfter + time.Second)); len(health) != 0 {
		t.Fatalf("stale boards listed: %+v", health)
	}
}

func TestFeedBootHealthStaysWithSession(t *testing.T) {
	s := New(1)
	now := time.Now()
	f := boardReport("s", 2, now, nil)
	count := uint8(3)
	f.Details.Boot = &ingest.BoardBoot{ResetReason: "panic", JournalBoot: 91, FaultStreak: &count}
	s.Apply(f)
	s.Apply(boardReport("s", 1, now.Add(time.Second), nil))
	h := s.FeedBoardHealth(now)["s"]
	if h.Boot == nil || h.Boot.JournalBoot != 91 || h.Session != "boot-a" || h.UptimeMS != 120000 {
		t.Fatalf("boot evidence lost on replay: %+v", h)
	}
	*h.Boot.FaultStreak = 0
	if *s.FeedBoardHealth(now)["s"].Boot.FaultStreak != 3 {
		t.Fatal("streak aliases store")
	}
	if len(s.FeedBoardHealth(now.Add(boardStaleAfter+time.Second))) != 0 {
		t.Fatal("stale boot")
	}
	next := boardReport("s", 1, now.Add(2*time.Second), nil)
	next.Session = "boot-b"
	next.Details = &ingest.ObserverDetails{Timing: &ingest.BoardTiming{}}
	s.Apply(next)
	if _, ok := s.FeedBoardHealth(now.Add(3 * time.Second))["s"]; ok {
		t.Fatal("carried previous boot into new session")
	}
}
