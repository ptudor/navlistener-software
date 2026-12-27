package state

import (
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// NavICPair is a matched pair of consecutive primary subframes from one
// receiver. It is a report of the broadcast, separate from orbit propagation.
type NavICPair struct {
	Clock *frame.NavICClock `json:"clock"`
	Orbit *frame.NavICOrbit `json:"orbit"`
	At    int64             `json:"received_at"`
}

// At most one page per satellite and signal, retained under monitoringMu.
// Never join primary data across sources, sessions or a replay boundary.
type regionalPage struct {
	source, session string
	at              time.Time
	l6              *frame.QZSSL6
	navic           *frame.NavICSPS
	pair            *NavICPair
}

// A page is evidence only after both the receiver and the independent
// broadcast checks pass. Dispatch on the normalized signal so the same
// checks apply to SFRBX, the original GNF1 type-zero records and SBF. Keep
// the historian's native words or block and header unchanged.
func (s *Store) applyRegional(f *ingest.RawFrame) bool {
	p := regionalPage{source: f.Source, session: f.Session, at: f.ObservationTime()}
	var err error
	var kind decodeKind
	switch {
	case f.GnssID == gnss.QZSS && (f.MsgType == 4270 || f.MsgType == 4271):
		kind = kindL6
		p.l6, err = frame.DecodeQZSSL6(f.Words)
		if err == nil && (p.l6.SV != f.SvID || (p.l6.Channel == "L6D") != (f.SigID == ingest.SignalL6D)) {
			err = frame.ErrL6PRN
		}
	case f.GnssID == gnss.NavIC && f.SigID == 0:
		kind = kindNavIC
		p.navic, err = frame.DecodeNavICL5(f.Words)
		if err == nil && p.navic.Message != nil && p.navic.Message.PRN != f.SvID {
			err = frame.ErrNavICFormat
		}
	default:
		return false
	}
	if err != nil {
		s.countDecodeFailure(f, kind, err)
		return false
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), decodeKindLabels[kind].name).Inc()
	}
	s.recordCapability(f, f.GnssID, f.SigID, p.at)
	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
	s.monitoringMu.Lock()
	defer s.monitoringMu.Unlock()
	old := s.regional[key]
	if !p.at.After(old.at) {
		return true
	}
	if a, b := old.navic, p.navic; a != nil && b != nil && old.source == p.source && old.session == p.session &&
		!a.Alert && !b.Alert && !a.Idle && !b.Idle && p.at.Sub(old.at) <= 24*time.Second &&
		b.Subframe == a.Subframe+1 && b.NextTOW == a.NextTOW+12 {
		// IRNSS SPS §6.1.2. SF2 has no issue number. Matching toc/toe
		// and an uninterrupted subframe sequence are both required.
		if a.Clock != nil && b.Orbit != nil && a.Clock.Toc == b.Orbit.Toe {
			p.pair = &NavICPair{Clock: a.Clock, Orbit: b.Orbit, At: p.at.Unix()}
		} else if b.Subframe >= 3 {
			p.pair = old.pair
		}
	}
	s.regional[key] = p
	return true
}

// Only the reception view carries these details. A stale page must not
// become a new alert or a precision correction by surviving on an SV row.
func (s *Store) includeRegional(out map[string]FeedSV, now time.Time) {
	s.monitoringMu.Lock()
	defer s.monitoringMu.Unlock()
	for k, p := range s.regional {
		if now.Before(p.at) || now.Sub(p.at) > freshReceiverWindow {
			continue
		}
		name := k.Name()
		row, ok := out[name]
		if !ok || !s.receivedSignals[k].Equal(p.at) {
			continue
		}
		row.QZSSL6, row.NavICL5 = p.l6, p.navic
		if p.pair != nil && now.Unix()-p.pair.At < 48 {
			row.NavICPair = p.pair
		}
		out[name] = row
	}
}
