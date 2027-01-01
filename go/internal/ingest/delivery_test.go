package ingest

import (
	"encoding/binary"
	"github.com/ptudor/navlistener/internal/wire"
	"testing"
	"time"
)

func TestNegotiatedDelivery(t *testing.T) {
	for _, version := range []uint8{0, 1, 2} {
		reports := make(chan wire.DeliveryReport, 4)
		addr, out := startPushServer(t, t.Context(), tokenAuth("test-device", "example", "ubx"), func(s *PushServer) {
			s.SetDelivery(func(station, boot string, report wire.DeliveryReport, at time.Time) {
				if station != "test-device" || boot != "boot-test" || at.IsZero() {
					t.Error("wrong report provenance")
				}
				reports <- report
			})
		})
		conn := dialPush(t, addr)
		defer conn.Close()
		if err := wire.WriteHello(conn, wire.HelloMsg{Token: "example", Station: "test-device", Feed: "ubx", Session: "boot-test", Delivery: version}); err != nil {
			t.Fatal(err)
		}
		ft, payload, err := wire.ReadFrame(conn)
		w, e := parseWelcome(payload)
		if err != nil || e != nil || ft != wire.Welcome || !w.OK || (w.Delivery == 1) != (version == 1) {
			t.Fatalf("welcome %+v %v", w, err)
		}
		b := make([]byte, 76)
		b[0] = 1
		for pos, v := range map[int]uint32{4: 300, 8: 130, 12: 145, 16: 140, 20: 3, 24: 111, 28: 1024, 32: 2, 36: 16, 52: 0xffffffff, 64: 145} {
			binary.BigEndian.PutUint32(b[pos:], v)
		}
		for _, body := range [][]byte{b[:75], b, b} {
			if err := wire.WriteFrame(conn, wire.Delivery, body); err != nil {
				t.Fatal(err)
			}
		}
		if err := wire.WriteFrame(conn, wire.Ping, nil); err != nil {
			t.Fatal(err)
		}
		if ft, _, err = wire.ReadFrame(conn); err != nil || ft != wire.Pong || len(out) != 0 {
			t.Fatal("report produced DATA or ACK", ft, err)
		}
		if version == 1 {
			select {
			case r := <-reports:
				if r.Active != 145 || r.Oldest != 130 || r.Replies != 0 {
					t.Fatal(r)
				}
			default:
				t.Fatal("no report")
			}
		}
		if len(reports) != 0 {
			t.Fatal("unnegotiated or repeated delivery accepted")
		}
	}
}
