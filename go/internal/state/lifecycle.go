package state

import (
	"sync/atomic"
	"time"
)

// Generation changes whenever the whole materialized view is invalidated.
// Feed builders compare it before/after a render so a concurrent reset cannot
// produce a body assembled partly from pre-withdrawal and partly from new state.
func (s *Store) Generation() uint64 { return s.generation.Load() }

// Reset conservatively drops the complete audience materialization. The state
// is merged across sources, so exact subtraction of one withdrawn observer is
// not sound: its ephemeris may have won freshest-value selection and influenced
// confidence, detector inputs, RF baselines, and almanac state. Rebuilding from
// post-change receipts is the fail-closed operation.
func (s *Store) Reset() {
	for _, shard := range s.shards {
		shard.mu.Lock()
	}
	s.sbasMu.Lock()
	s.gloAlmMu.Lock()
	s.almMu.Lock()
	s.rfMu.Lock()
	s.capMu.Lock()
	s.monitoringMu.Lock()

	for _, shard := range s.shards {
		shard.m = make(map[Key]*svState)
	}
	s.sbas = make(map[int]*sbasState)
	// A withdrawn station's pages may be part of a message under assembly and
	// its messages may be the corrections served.
	s.hasMu.Lock()
	s.has = newHASService()
	s.hasMu.Unlock()
	// A withdrawn station's messages may be the augmentation set and the
	// reports served.
	s.l1sMu.Lock()
	s.l1s = newL1SService()
	s.l1sMu.Unlock()
	s.gloAlmanac = make(map[int]gloAlmSlot)
	s.gloNA = 0
	s.almanacs = make(map[almanacKey]keplerAlmanac)
	s.almanacRecords = make(map[almanacRecordKey]almanacSourceRecord)
	s.bdsAlmRef = time.Time{}
	s.bdsAlmRefTOW = 0
	s.bdsAlmRefWN = 0
	s.bdsAlmRefAt = time.Time{}
	s.rf = make(map[string]*rfStation)
	s.boards = make(map[string]*boardStation)
	s.resetPublicStationsLocked()
	// Integrity checks hold the same withdrawn receipts in their histories; the
	// configuration (integrityCfg) is not authorization evidence and stays.
	s.integrity = make(map[string]*integrityStation)
	s.agcRestore = make(map[string]map[int]agcBaseline)
	s.gainRestore = make(map[string]map[uint8]agcBaseline)
	s.caps = make(map[string]*capStation)
	clear(s.sbfLastMeasured)
	// Declarations are authorization evidence too. They are relearned from
	// post-change trusted receipts; retaining them could expose a withdrawn
	// station through capability reports/events even with no new nav frames.
	s.declared = nil
	clear(s.monitoringRoster)
	clear(s.receivedSignals)
	clear(s.regional)
	// A withdrawn station's satellite counts are its receipts too.
	s.skyMu.Lock()
	clear(s.sky)
	s.skySampled = time.Time{}
	s.generation.Add(1)
	s.skyMu.Unlock()

	s.monitoringMu.Unlock()
	s.capMu.Unlock()
	s.rfMu.Unlock()
	s.almMu.Unlock()
	s.gloAlmMu.Unlock()
	s.sbasMu.Unlock()
	for i := len(s.shards) - 1; i >= 0; i-- {
		s.shards[i].mu.Unlock()
	}
}

// Compile-time assertion that Store keeps an atomic generation counter. The
// named type is used only to make lifecycle.go's ownership explicit.
type storeGeneration = atomic.Uint64
