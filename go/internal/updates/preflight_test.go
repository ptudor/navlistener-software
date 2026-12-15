package updates

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ptudor/navlistener/internal/wire"
)

// TestPreflightReadsWithoutTheInstanceLock: a configuration check must refuse
// exactly the state file Open would refuse, while a daemon that holds the
// instance lock keeps it and the check creates nothing.
func TestPreflightReadsWithoutTheInstanceLock(t *testing.T) {
	m, c := setup(t) // holds the lock and has committed one record
	if err := c.Preflight(); err != nil {
		t.Fatalf("preflight beside the running manager: %v", err)
	}
	if _, err := Open(c); err == nil {
		t.Fatal("instance lock was lost to the preflight")
	}
	m.Close()

	if err := os.Chmod(c.StateFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Preflight(); err == nil || !strings.Contains(err.Error(), "private") {
		t.Errorf("group-readable state: err = %v, want a privacy refusal", err)
	}
	if err := os.Chmod(c.StateFile, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.StateFile, []byte(`{"k":{"device":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Preflight(); err == nil || !strings.Contains(err.Error(), "invalid persisted update record") {
		t.Errorf("record under a foreign key: err = %v, want a record refusal", err)
	}
	if err := os.WriteFile(c.StateFile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Preflight(); err == nil {
		t.Error("truncated state file accepted")
	}
	if err := os.Remove(c.StateFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.StateFile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.Preflight(); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("directory in place of the state file: err = %v, want a regular-file refusal", err)
	}

	// Nothing on disk yet is the first-start case: fine, and still nothing on disk.
	fresh := c
	fresh.StateFile = filepath.Join(t.TempDir(), "state", "updates.json")
	if err := fresh.Preflight(); err != nil {
		t.Fatalf("absent state file refused: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(fresh.StateFile)); !os.IsNotExist(err) {
		t.Fatalf("preflight created the state directory: %v", err)
	}
	if (Config{}).Preflight() != nil {
		t.Fatal("disabled update controls have nothing to preflight")
	}
}

func TestStateValidationAndRestart(t *testing.T) {
	m, c := setup(t)
	id := strings.Repeat("b", 32)
	cmd := wire.UpdateCommand{Action: 4}
	first, err := m.request("operator-1", enrolled, id, cmd)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	original, err := os.ReadFile(c.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	check := func(data []byte, bad bool) {
		t.Helper()
		if err := os.WriteFile(c.StateFile, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.Preflight(); (err != nil) != bad {
			t.Fatalf("preflight %v want bad %t", err, bad)
		}
		got, err := Open(c)
		if (err != nil) != bad {
			t.Fatalf("startup %v want bad %t", err, bad)
		}
		if got != nil {
			got.Close()
		}
		if after, err := os.ReadFile(c.StateFile); err != nil || string(after) != string(data) {
			t.Fatal("state was rewritten")
		}
	}
	check([]byte("null"), true)
	check([]byte("{}"), false)
	for _, damage := range []func(*Record){
		func(r *Record) { r.Requests[0].Actor = "" },
		func(r *Record) { r.Requests[0].Command.Action = 5 },
		func(r *Record) { r.Command.ID = 0 },
		func(r *Record) { r.Transitions[0].Status.State = "invalid" },
		func(r *Record) { r.Status.Received = 2 },
	} {
		var records map[string]Record
		if err := json.Unmarshal(original, &records); err != nil {
			t.Fatal(err)
		}
		r := records[enrolled.key()]
		damage(&r)
		records[enrolled.key()] = r
		data, _ := json.Marshal(records)
		check(data, true)
	}
	first.HardwareTrust = ""
	first.Transitions[0].HardwareTrust = ""
	first.Requests = nil
	data, _ := json.Marshal(map[string]Record{enrolled.key(): first})
	check(data, false)
	restarted, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restarted.BeginSession(context(), "again")
	if err := restarted.Report(context(), testOwner(restarted, context()), "again", 1, *first.Status); err != nil {
		t.Fatal(err)
	}
	if replay, err := restarted.request("operator-1", enrolled, id, cmd); err != nil || replay.Command.ID != first.Command.ID {
		t.Fatalf("replay %v", err)
	}
}
