package main

import (
	"math"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/wire"
)

// Count each admitted DATA sequence once, including replays that fill holes.
// The first receipt is the baseline, never assume a collector started at #1.
// Keep a bounded list of missing ranges rather than one entry per packet.
type hole struct{ low, high uint64 }
type sequenceSpan struct {
	first, high, received uint64
	gaps                  []hole
	unknown               bool
}

func (s *sequenceSpan) add(n uint64) bool {
	if n == 0 {
		return false
	}
	if s.first == 0 {
		s.first = n
		s.high = n
		s.received = 1
		return true
	}
	if n > s.high {
		if n-s.high > 1 && !s.unknown {
			if len(s.gaps) == 64 {
				s.unknown = true
				s.gaps = nil
			} else {
				s.gaps = append(s.gaps, hole{s.high + 1, n - 1})
			}
		}
		s.high = n
		s.received++
		return true
	}
	for i, g := range s.gaps {
		if n < g.low {
			break
		}
		if n > g.high {
			continue
		}
		switch {
		case g.low == g.high:
			s.gaps = append(s.gaps[:i], s.gaps[i+1:]...)
		case n == g.low:
			s.gaps[i].low++
		case n == g.high:
			s.gaps[i].high--
		case len(s.gaps) == 64:
			s.unknown = true
			s.gaps = nil
		default:
			s.gaps = append(s.gaps, hole{})
			copy(s.gaps[i+2:], s.gaps[i+1:])
			s.gaps[i].high = n - 1
			s.gaps[i+1] = hole{n + 1, g.high}
		}
		s.received++
		return true
	}
	return false
}

type deliveryState struct {
	session                        string
	epoch, seen, observed, receipt time.Time
	span                           sequenceSpan
	reported                       time.Time
	report                         wire.DeliveryReport
	// Preserve short peaks across metrics scrapes, including delayed network
	// reports from observers that predate the out-of-band snapshot.
	start, end time.Time
	peak       float64
	maxQueue   uint32
	queueSeen  bool
}
type deliveryBook struct {
	sync.Mutex
	stations map[string]*deliveryState
}

// Caller holds the lock. A disk feeder can send a previous session after a
// newer one. Never switch back on an older observation or a queued callback.
func (b *deliveryBook) state(id, session string, at, stamp time.Time) *deliveryState {
	if b.stations == nil {
		b.stations = make(map[string]*deliveryState)
	}
	d := b.stations[id]
	if d != nil && d.session != session {
		if at.Before(d.seen) || (!stamp.IsZero() && !stamp.After(d.observed)) {
			return nil
		}
		d = nil
	}
	if d == nil {
		d = &deliveryState{session: session, epoch: at}
		b.stations[id] = d
	}
	if at.After(d.seen) {
		d.seen = at
	}
	return d
}

func (d *deliveryState) delayed(start time.Time, seconds float64) {
	if d.start.IsZero() || !d.end.IsZero() {
		d.start = start
		d.end = time.Time{}
		d.peak = 0
		d.maxQueue = 0
		d.queueSeen = false
	}
	d.peak = max(d.peak, seconds)
}
func (d *deliveryState) backlog(n uint32) {
	if !d.start.IsZero() && d.end.IsZero() {
		d.maxQueue = max(d.maxQueue, n)
		d.queueSeen = true
	}
}

// A report is current device context only. It cannot advance the observed
// timestamp, the sequence span, the live projection or the durable watermark.
func (b *deliveryBook) report(id, session string, v wire.DeliveryReport, at time.Time) {
	b.Lock()
	defer b.Unlock()
	d := b.state(id, session, at, time.Time{})
	if d == nil || !at.After(d.reported) {
		return
	}
	d.reported = at
	d.report = v
	d.backlog(v.Queued)
}

func (b *deliveryBook) observe(f *ingest.RawFrame) {
	if !f.HasSeq || f.Seq == 0 || f.Session == "" {
		return
	}
	at := f.LocalRecv()
	stamp, ok := f.WallClockStamp()
	if !ok || stamp.IsZero() || stamp.After(at.Add(time.Second)) {
		stamp = time.Time{}
	} else if stamp.After(at) {
		stamp = at
	}
	b.Lock()
	defer b.Unlock()
	if old := b.stations[f.Source]; old != nil && old.session != f.Session && stamp.IsZero() {
		return
	}
	d := b.state(f.Source, f.Session, at, stamp)
	if d == nil || !d.span.add(f.Seq) || stamp.IsZero() {
		return
	}
	if f.Details != nil {
		if n := f.Details.Network; n != nil && stamp.After(d.start) {
			d.backlog(n.SpoolRecords)
		}
		return
	}
	if !stamp.After(d.observed) {
		return
	}
	delay := at.Sub(stamp).Seconds()
	// Start at the last good sample for an actual silence. If delivery
	// continued, start at the first crossing of the 30-second target.
	if delay >= 30 || (!d.receipt.IsZero() && at.Sub(d.receipt) >= 30*time.Second) {
		start := at
		if !d.receipt.IsZero() {
			start = d.receipt
		}
		d.delayed(start, delay)
		if !d.reported.IsZero() && !at.Before(d.reported) && at.Sub(d.reported) < 45*time.Second {
			d.backlog(d.report.Queued)
		}
	}
	if delay < 30 && !d.start.IsZero() && d.end.IsZero() {
		d.end = at
	}
	d.observed = stamp
	d.receipt = at
}

func unixSeconds(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }
func (d *deliveryState) fields(emit func(string, float64)) {
	emit("epoch", unixSeconds(d.epoch))
	if d.span.first != 0 && !d.span.unknown {
		emit("expected", float64(d.span.high-d.span.first+1))
		emit("received", float64(d.span.received))
	}
	if !d.receipt.IsZero() {
		emit("observed", unixSeconds(d.observed))
		emit("receipt", unixSeconds(d.receipt))
		emit("delay", d.receipt.Sub(d.observed).Seconds())
	}
	if !d.start.IsZero() {
		emit("start", unixSeconds(d.start))
		if !d.end.IsZero() {
			emit("end", unixSeconds(d.end))
		}
		emit("peak_delay", d.peak)
		if d.queueSeen {
			emit("peak_records", float64(d.maxQueue))
		}
	}
	if d.reported.IsZero() {
		return
	}
	r := d.report
	emit("report", unixSeconds(d.reported))
	emit("oldest", float64(r.Oldest))
	emit("peak_age", float64(r.Peak))
	emit("records", float64(r.Queued))
	emit("load", max(float64(r.Queued)/float64(r.Frames), float64(r.Used)/float64(r.Bytes)))
	emit("drops", float64(r.Dropped))
	if r.ACKAge != math.MaxUint32 {
		emit("ack_age", float64(r.ACKAge))
	}
	if r.ProbeAge != math.MaxUint32 {
		emit("probe_age", float64(r.ProbeAge))
		emit("replies", float64(r.Replies))
	}
	if r.EndAge != math.MaxUint32 {
		emit("end_age", float64(r.EndAge))
		emit("duration", float64(r.LastDuration))
		emit("last_drops", float64(r.LastDrops))
	}
	emit("active", float64(r.Active))
	emit("active_drops", float64(r.ActiveDrops))
}

func (b *deliveryBook) snapshot(now time.Time) []prometheus.Metric {
	b.Lock()
	rows := make(map[string]deliveryState, len(b.stations))
	for k, d := range b.stations {
		if now.Sub(d.seen) > 24*time.Hour {
			delete(b.stations, k)
			continue
		}
		rows[k] = *d
	}
	b.Unlock()
	// No network writes or metric construction under the ingestion lock.
	var out []prometheus.Metric
	for id, d := range rows {
		d.fields(func(name string, v float64) {
			out = append(out, prometheus.MustNewConstMetric(readingDesc, prometheus.GaugeValue, v, id, "delivery_"+name, "0"))
		})
	}
	return out
}
