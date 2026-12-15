package updates

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/ptudor/navlistener/internal/wire"
)

func TestStorageFaultKeepsDeliveryPending(t *testing.T) {
	m, _ := setup(t)
	ctx := context()
	owner := testOwner(m, ctx)
	r, err := m.request("operator-1", enrolled, strings.Repeat("f", 32), wire.UpdateCommand{Action: 1})
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, 140)
	frame[0], frame[1], frame[2], frame[3] = 1, 1, 3, 11
	frame[73], frame[75] = 5, 1
	for i := 0; i < 2; i++ {
		status, err := wire.DecodeUpdateStatus(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err = m.Report(ctx, owner, "boot-1", uint64(i+2), *status); err != nil {
			t.Fatal(err)
		}
		pending := m.Pending(ctx, owner)
		if i == 0 {
			cmd, err := wire.DecodeUpdateCommand(pending)
			if err != nil || cmd != r.Command {
				t.Fatal("lost retry after storage fault", err)
			}
			binary.BigEndian.PutUint64(frame[64:], cmd.ID)
		} else if pending != nil {
			t.Fatal("replayed after durable acceptance")
		}
	}
}
