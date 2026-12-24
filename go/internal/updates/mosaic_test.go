package updates

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ptudor/navlistener/internal/wire"
)

func TestMosaicGrantAndPinnedCommands(t *testing.T) {
	for name, action := range map[string]uint8{"stage-mosaic-1.1.0": wire.StageMosaic110, "install-mosaic-1.1.0": wire.InstallMosaic110} {
		t.Run(name, func(t *testing.T) {
			m, _ := setup(t)
			owner := testOwner(m, context())
			send := func() int {
				req := httptest.NewRequest("POST", "/gnss/api/v2/updates", strings.NewReader(`{"observer_id":"observer-1","request_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","action":"`+name+`","generation":"13","release":"32"}`))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				m.ServeHTTP(w, req)
				return w.Code
			}
			if send() != 403 {
				t.Fatal("ordinary update credential could service receiver")
			}
			m.config.Principals[0].ReceiverFirmware = true
			if send() != 409 {
				t.Fatal("unmatched observer release")
			}
			if err := m.Report(context(), owner, "boot-1", 2, wire.UpdateStatus{Mode: "install", Channel: "lab", State: "idle", Layout: 3, Running: 32}); err != nil {
				t.Fatal(err)
			}
			if send() != 202 {
				t.Fatal("scoped request refused")
			}
			cmd, err := wire.DecodeUpdateCommand(m.Pending(context(), owner))
			if err != nil || cmd.Action != action || cmd.Release != 32 || cmd.Generation != 13 {
				t.Fatal(cmd, err)
			}
			for _, field := range []string{"generation", "release", "hint"} {
				invalid := cmd
				switch field {
				case "generation":
					invalid.Generation = 0
				case "release":
					invalid.Release = 0
				case "hint":
					invalid.Hint = true
				}
				if invalid.Valid() {
					t.Fatal("accepted invalid " + field)
				}
			}
			m.config.Principals[0].ReceiverFirmware = false
			if m.Pending(context(), owner) != nil {
				t.Fatal("command outlived its grant")
			}
		})
	}
}
