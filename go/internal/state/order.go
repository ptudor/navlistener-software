package state

import (
	"github.com/ptudor/navlistener/internal/ingest"
	"time"
)

// A sequence orders one boot. Observation time still orders delayed captures
// and reconnects. Receipts belong to contact accounting, never to this clock.
type sampleOrder struct {
	at        time.Time
	session   string
	seq       uint64
	sequenced bool
}

func (o *sampleOrder) accept(f *ingest.RawFrame, equal bool) bool {
	at := f.Recv
	same := o.session == f.Session
	if at.Before(o.at) || (same && o.sequenced && f.HasSeq && f.Seq <= o.seq) {
		return false
	}
	if !equal && same && !o.at.IsZero() && at.Equal(o.at) && !(o.sequenced && f.HasSeq) {
		return false
	}
	*o = sampleOrder{at, f.Session, f.Seq, f.HasSeq}
	return true
}

type navKey struct {
	source        string
	signal, field int
}
type navOrder map[navKey]sampleOrder

// Page numbers are nonnegative. Different page types may also carry the same
// scalar or clock, with a separate watermark for each such product.
const (
	navAlert = -1 - iota
	navClock
	navHealth
	navFlags
	navAccuracy
	navOrbitAccuracy
	navSet
	navOSNMA
	navAlmanac
)

func (order *navOrder) accept(f *ingest.RawFrame, field int) bool {
	if *order == nil {
		*order = make(navOrder)
	}
	key := navKey{f.Source, f.SigID, field}
	previous := (*order)[key]
	if !previous.accept(f, true) {
		return false
	}
	(*order)[key] = previous
	return true
}

func (s *Store) acceptSet(st *svState, f *ingest.RawFrame, applied time.Time) bool {
	return !s.staleReplay(f, applied) && st.order.accept(f, navSet)
}
