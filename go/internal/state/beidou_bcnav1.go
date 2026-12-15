package state

import (
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// bcnav1Signal is the receiver's signal number for the B1C data component,
// which carries B-CNAV1. The satellite's row is C##@6.
const bcnav1Signal = 6

// applyBeiDouBCNAV1 folds one B-CNAV1 subframe (BDS-SIS-B1C-1.0) into the
// satellite's B1C row. A frame is three subframes that arrive as three
// messages (frame.DecodeBeiDouBCNAV1):
//
//   - Subframe 1 names the satellite. It is the only one that does, so its PRN
//     must be the receiver's satellite number; it gives reception and nothing else.
//   - Subframe 2 is one complete ephemeris and clock set with its issue of
//     data, so nothing is assembled across messages.
//   - Subframe 3 is one page: the health and the B1C integrity flags on every
//     defined page, and by page the accuracy indices, the BDGIM coefficients,
//     the BDT-UTC offset or a midi almanac of another satellite.
//
// The row is served from its first subframe 2, as every decoded row is served
// from its first ephemeris. Its fields are the ones B-CNAV2 fills for B2a,
// because the two messages carry the same blocks. The reduced almanacs (page 2) and the earth
// orientation and BDT-GNSS offset parameters (page 3) are not decoded, as
// B-CNAV2's types 31 to 33 are not.
func (s *Store) applyBeiDouBCNAV1(f *ingest.RawFrame) {
	if s.foldBeiDouBCNAV1(f) && f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, f.LocalRecv())
	}
}

func (s *Store) foldBeiDouBCNAV1(f *ingest.RawFrame) bool {
	m, err := frame.DecodeBeiDouBCNAV1(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindBCNAV1, err)
		return false
	}
	// The PRN is inside the subframe's own code (ICD Figure 6-5) and the
	// receiver's satellite number is outside it. A subframe that is sound and
	// names another satellite is mis-attributed, and gives nothing: no
	// reception, no capability. PRN 0 is outside the effective range and never
	// equals a satellite number the ingest envelope admits.
	if m.Subframe == 1 && m.PRN != f.SvID {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "prn_mismatch").Inc()
		}
		return false
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "bcnav1").Inc()
	}
	recv := f.LocalRecv()

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay

	if !st.order.accept(f, int(m.Subframe)*256+int(m.PageID)) {
		return true
	}
	switch m.Subframe {
	case 2:
		s.foldBCNAV1Ephemeris(st, f, m)
	case 3:
		// An undefined page type passed its CRC, so it was received; the ICD
		// says nothing of its content, and reading flags from it would invent them.
		if m.Defined() {
			s.foldBCNAV1Page(st, f, m)
		}
	}
	return true
}

// foldBCNAV1Page applies a defined subframe 3 page. The health, the flags and
// the accuracy indices are what the satellite is saying now, outside every
// issue of data, so the newest page wins as it arrives.
func (s *Store) foldBCNAV1Page(st *svState, f *ingest.RawFrame, m *frame.BeiDouBCNAV1) {
	if st.order.accept(f, navHealth) {
		st.health, st.haveHealth = m.HS, true
		st.bdsDIF, st.bdsSIF, st.bdsAIF, st.bdsSISMAI, st.haveBdsFlags = m.DIF, m.SIF, m.AIF, m.SISMAI, true
	}
	if m.HasSISAIoe || m.HasSISAIoc {
		// The packed raw index of accSISAIRaw. A page carries SISAIoe, the
		// SISAIoc block, or both; the part a page lacks keeps its last value.
		oe, oc := 0, 0
		if st.accKind == accSISAIRaw {
			oe, oc = st.accIdx>>11, st.accIdx&0x7FF
		}
		if m.HasSISAIoe && st.order.accept(f, navOrbitAccuracy) {
			oe = m.SISAIoe
		}
		if m.HasSISAIoc && st.order.accept(f, navAccuracy) {
			oc = m.SISAIocb<<6 | m.SISAIoc1<<3 | m.SISAIoc2
		}
		st.accKind, st.accIdx = accSISAIRaw, oe<<11|oc
	}
	switch m.PageID {
	case 1:
		st.bdgim, st.haveBDGIM = m.BDGIM, true
		u := m.UTC
		st.bdtUTC = &u
	case 4:
		if m.Almanac != nil {
			s.applyBeiDouAlmanac(almanacSourceBeiDouBCNAV1, st.key.Sv, m.Almanac, f.Recv)
		}
	}
}

// foldBCNAV1Ephemeris applies a subframe 2. The orbit changes with its IODE
// and the clock with its IODC, independently, and a set that repeats the
// served one changes nothing.
func (s *Store) foldBCNAV1Ephemeris(st *svState, f *ingest.RawFrame, m *frame.BeiDouBCNAV1) {
	st.checkBroadcastWN(f.Recv, gnsstime.SysBeiDou, m.WN, 13)
	eph, clk, err := m.Ephemeris(st.key.Sv)
	if err != nil {
		return
	}
	ephChanged := !st.haveEph || m.IODE != st.iod || eph != st.eph
	clkChanged := !st.haveClk || !st.haveBcIOD || m.IODC != st.bcIODC || clk != st.clk
	if !ephChanged && !clkChanged {
		return
	}
	// A replayed older set never replaces the live one (staleReplay). The week
	// check above is per broadcast and already made.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	recv := f.LocalRecv()
	receipt := productReceipt{local: recv, feeder: f.Recv}
	if ephChanged && st.haveEph {
		s.computeDisco(st, eph, clk, recv)
	}
	if ephChanged {
		st.eph, st.iod, st.haveEph = eph, m.IODE, true
		st.ephAt = recv       // collector-local
		st.ephRecvAt = f.Recv // forensic stamp for the replay-aware serving cap
	}
	if clkChanged {
		if !st.haveClk || clk.TGD != st.clk.TGD {
			st.groupDelayReceipt = receipt
		}
		st.clockReceipt = receipt
		st.clk, st.haveClk = clk, true
		// The clock's group delay is the message's own TGD_B1Cp + ISC_B1Cd.
		st.bcIODC, st.haveBcIOD, st.clkHasBcTGD = m.IODC, true, true
	}
}
