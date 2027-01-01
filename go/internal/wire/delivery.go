package wire

import (
	"encoding/binary"
	"math"
)

// DeliveryReport is a volatile diagnostic, never a sequenced observation.
// Ages are monotonic seconds on the feeder. MaxUint32 means no event yet.
type DeliveryReport struct {
	Replies                                uint8
	Uptime, Oldest, Peak, ACKAge, ProbeAge uint32
	Used, Bytes, Queued, Frames            uint32
	Dropped, LastDrops, ActiveDrops        uint64
	LastDuration, EndAge, Active           uint32
}

func DecodeDelivery(b []byte) (DeliveryReport, bool) {
	if len(b) != 76 || b[0] != 1 || b[2] != 0 || b[3] != 0 {
		return DeliveryReport{}, false
	}
	u32, u64 := binary.BigEndian.Uint32, binary.BigEndian.Uint64
	d := DeliveryReport{
		Replies: b[1], Uptime: u32(b[4:]), Oldest: u32(b[8:]), Peak: u32(b[12:]), ACKAge: u32(b[16:]), ProbeAge: u32(b[20:]),
		Used: u32(b[24:]), Bytes: u32(b[28:]), Queued: u32(b[32:]), Frames: u32(b[36:]), Dropped: u64(b[40:]),
		LastDuration: u32(b[48:]), EndAge: u32(b[52:]), LastDrops: u64(b[56:]), Active: u32(b[64:]), ActiveDrops: u64(b[68:]),
	}
	age := func(s uint32) bool { return s == math.MaxUint32 || s <= d.Uptime }
	ok := d.Oldest <= d.Peak && d.Peak <= d.Uptime && age(d.ACKAge) && age(d.ProbeAge) &&
		(d.Replies <= 6 || d.Replies == 255) && (d.Replies == 255) == (d.ProbeAge == math.MaxUint32) &&
		d.Bytes > 0 && d.Frames > 0 && d.Used <= d.Bytes && d.Queued <= d.Frames && d.Queued <= d.Used &&
		(d.Queued == 0) == (d.Used == 0) && (d.Queued > 0 || d.Oldest == 0) &&
		d.Active <= d.Uptime && d.LastDrops <= d.Dropped && d.ActiveDrops <= d.Dropped-d.LastDrops &&
		((d.EndAge == math.MaxUint32 && d.LastDuration == 0 && d.LastDrops == 0) ||
			(d.EndAge <= d.Uptime && d.LastDuration <= d.Uptime-d.EndAge))
	if !ok {
		return DeliveryReport{}, false
	}
	return d, true
}
