package state

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// Galileo High Accuracy Service (docs/OUTPUT.md §1.6, GAL-HAS-SIS-ICD 1.0).
//
// HAS is one stream of correction messages, sent in pieces by whichever
// Galileo satellites are connected to an uplink: every second each of them
// transmits one E6-B page, either a row of a Reed-Solomon coded message or a
// dummy page. The state here is therefore not per satellite. Each page marks
// its satellite as relaying, each station's pages are assembled into
// messages, and a decoded message replaces the service's corrections.
//
// Pages are assembled per station, never pooled. A message is identified only
// by a five-bit ID that comes round again within minutes, so its pages are
// told apart from the next user of that ID by time, and two stations' clocks
// may differ by more than that. A page from the wrong message does not fail
// the Reed-Solomon recovery: it yields a wrong message.

const (
	// hasSignal is the u-blox signal id of E6-B, the component that carries C/NAV.
	hasSignal = 8

	// hasMessageTimeout bounds one message's reception: pages of a message ID
	// received longer apart belong to different messages (ICD §6.4.1).
	hasMessageTimeout = 150 * time.Second

	// hasMaskLifetime is how long a mask may serve messages that only name it.
	// A Mask ID has one definition within any 30 minutes (ICD §7.6.1); after
	// that the ID may name another set of satellites.
	hasMaskLifetime = 30 * time.Minute

	// hasDoNotUseHold keeps the service excluded after a page with the "don't
	// use" status: pages received in that time are not assembled. The ICD says
	// to stop using HAS and to discard what was received (Table 9) and gives no
	// interval; this is the collector's choice, the same minute a received SBAS
	// MT0 holds for (sbasType0Hold), so the status recovers on its own once the
	// satellites stop sending it.
	hasDoNotUseHold = 60 * time.Second

	// hasRelayWindow is how recently a satellite must have sent a page to be
	// listed as relaying, the staleness bound the station feeds share.
	hasRelayWindow = rfStaleAfter

	// hasRetain is how long the service's last state stays in RAM and in the
	// feed after the last page, so a gap in E6 reception reads as an old
	// timestamp, not as a service that was never heard.
	hasRetain = 24 * time.Hour

	// hasClockAhead is how far a message's reference time may lie ahead of the
	// station's own clock and still be taken as the current hour: the skew the
	// push path tolerates between a feeder and this host.
	hasClockAhead = ingest.RecvTimestampSlack
)

type hasStreamKey struct{ source, observer string }

// hasSlot is one message ID under assembly, or already recovered, at one station.
type hasSlot struct {
	size    int
	first   time.Time // the station's reception time of the first page
	pages   []frame.HASEncodedPage
	message []byte // the recovered message, once size pages have arrived
}

type hasStream struct {
	slots    [32]*hasSlot
	lastSeen time.Time
}

type hasRelay struct {
	lastSeen time.Time // any valid page, on this host's clock
	lastData time.Time // a page carrying HAS data
	status   frame.HASStatus
}

type hasSatellite struct {
	g  gnss.GNSSID
	sv int
}

// hasBlock is what one received block of corrections applies to and until when.
type hasBlock struct {
	ref      time.Time // the message's reference time
	validity time.Duration
	maskID   int
	iodSet   int
}

func (b hasBlock) current(now time.Time) bool {
	return b.validity > 0 && !now.After(b.ref.Add(b.validity))
}

type hasMask struct {
	mask *frame.HASMask
	ref  time.Time
}

type hasClock struct {
	hasBlock
	correction frame.HASClockCorrection
}

type hasService struct {
	streams map[hasStreamKey]*hasStream
	relays  map[int]*hasRelay

	lastPage    time.Time // the newest data page, on this host's clock
	lastStatus  frame.HASStatus
	doNotUseAt  time.Time
	lastMessage time.Time

	masks map[int]hasMask
	// latest names the mask and reference set of the newest decoded message.
	latest    hasBlock
	orbit     hasBlock
	orbits    map[hasSatellite]frame.HASOrbitCorrection
	clock     hasBlock // the newest clock message, full set or subset
	clocks    map[hasSatellite]hasClock
	codeBias  hasBlock
	codes     []frame.HASCodeBias
	phaseBias hasBlock
	phases    []frame.HASPhaseBias
}

func newHASService() hasService {
	return hasService{
		streams: make(map[hasStreamKey]*hasStream),
		relays:  make(map[int]*hasRelay),
		masks:   make(map[int]hasMask),
		orbits:  make(map[hasSatellite]frame.HASOrbitCorrection),
		clocks:  make(map[hasSatellite]hasClock),
	}
}

// supersede drops the corrections that belong to another set than the one
// named. Orbit and clock corrections can be related only when both their Mask
// ID and their IOD Set ID coincide (ICD §7.6.1), and the service is shown as
// one set, so a new set leaves nothing of the old one beside it. Biases name
// their satellites and signals through the mask alone.
func (h *hasService) supersede(maskID, iodSet int) {
	if h.orbit.maskID != maskID || h.orbit.iodSet != iodSet {
		h.orbit = hasBlock{}
		clear(h.orbits)
	}
	if h.clock.maskID != maskID || h.clock.iodSet != iodSet {
		h.clock = hasBlock{}
	}
	for key, clock := range h.clocks {
		if clock.maskID != maskID || clock.iodSet != iodSet {
			delete(h.clocks, key)
		}
	}
	if h.codeBias.maskID != maskID {
		h.codeBias, h.codes = hasBlock{}, nil
	}
	if h.phaseBias.maskID != maskID {
		h.phaseBias, h.phases = hasBlock{}, nil
	}
}

// discardContent drops every correction and every page under assembly.
func (h *hasService) discardContent() {
	clear(h.streams)
	clear(h.masks)
	clear(h.orbits)
	clear(h.clocks)
	h.latest, h.orbit, h.clock, h.codeBias, h.phaseBias = hasBlock{}, hasBlock{}, hasBlock{}, hasBlock{}, hasBlock{}
	h.codes, h.phases = nil, nil
}

func (s *Store) countHASMessage(result string) {
	if !s.projection {
		metrics.HASMessagesTotal.WithLabelValues(result).Inc()
	}
}

// applyGalileoHAS decodes one E6-B C/NAV page. A page that passes its checksum
// is the station's reception of that satellite's E6 signal whatever it
// carries; a data page also adds one row to the message its header names.
func (s *Store) applyGalileoHAS(f *ingest.RawFrame) {
	page, err := frame.DecodeGalileoCNAV(f.Words)
	if err != nil {
		if errors.Is(err, frame.ErrHASReserved) {
			if !s.projection {
				metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "has_reserved").Inc()
			}
			return
		}
		s.countDecodeFailure(f, kindHAS, err)
		return
	}
	if !s.projection {
		kind := "has_page"
		if page.Dummy {
			kind = "has_dummy"
		}
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), kind).Inc()
	}
	recv := f.LocalRecv()
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
		s.recordReception(f.GnssID, f.SvID, hasSignal, f.Source, f.ObservationTime())
	}

	s.hasMu.Lock()
	defer s.hasMu.Unlock()
	h := &s.has
	relay := h.relays[f.SvID]
	if relay == nil {
		relay = &hasRelay{}
		h.relays[f.SvID] = relay
	}
	if recv.After(relay.lastSeen) {
		relay.lastSeen = recv
	}
	if page.Dummy {
		return
	}
	if !recv.Before(relay.lastData) {
		relay.lastData, relay.status = recv, page.Status
	}
	if !recv.Before(h.lastPage) {
		h.lastPage, h.lastStatus = recv, page.Status
	}
	if page.Status == frame.HASStatusDoNotUse {
		if recv.After(h.doNotUseAt) {
			h.doNotUseAt = recv
		}
		h.discardContent()
		return
	}
	if !h.doNotUseAt.IsZero() && recv.Sub(h.doNotUseAt) < hasDoNotUseHold {
		return
	}
	// Message types other than 1 are reserved: their pages are received and
	// counted, and nothing can be read from them.
	if page.MessageType != 1 {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "has_reserved").Inc()
		}
		return
	}
	// Rows above the message's own pages and up to 32 are the zero fill of the
	// code's information vector. They are never transmitted (ICD §6.3) and no
	// message can be recovered with one.
	if page.PageID > page.MessageSize && page.PageID <= frame.HASMaxPages {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "has_page_id").Inc()
		}
		return
	}
	message, complete := s.assembleHASPage(f, page, recv)
	if !complete {
		return
	}
	s.foldHASMessage(f, message, recv)
}

// assembleHASPage adds a page to its station's message and reports the
// recovered message when this page completes it. Called with hasMu held.
func (s *Store) assembleHASPage(f *ingest.RawFrame, page *frame.GalileoCNAV, recv time.Time) ([]byte, bool) {
	h := &s.has
	key := hasStreamKey{source: f.Source, observer: f.Observer.ObserverID}
	stream := h.streams[key]
	if stream == nil {
		stream = &hasStream{}
		h.streams[key] = stream
	}
	stream.lastSeen = recv
	start := func() *hasSlot {
		slot := &hasSlot{size: page.MessageSize, first: f.Recv}
		stream.slots[page.MessageID] = slot
		return slot
	}
	slot := stream.slots[page.MessageID]
	if slot != nil && (slot.size != page.MessageSize || f.Recv.Sub(slot.first).Abs() > hasMessageTimeout) {
		if slot.message == nil {
			s.countHASMessage("incomplete")
		}
		slot = nil
	}
	if slot == nil {
		slot = start()
	}
	if slot.message != nil {
		// The message is already recovered. A further page of it must be the
		// row that message encodes to; one that is not belongs to a message
		// that took the ID over, or shows the recovered one was assembled wrong.
		if octets, err := frame.EncodeHASPage(slot.message, page.PageID); err == nil && octets == page.Encoded {
			return nil, false
		}
		s.countHASMessage("inconsistent")
		slot = start()
	}
	for i := range slot.pages {
		if slot.pages[i].PageID != page.PageID {
			continue
		}
		if slot.pages[i].Octets == page.Encoded {
			return nil, false // the same row again, from another satellite or a repeat
		}
		s.countHASMessage("inconsistent")
		slot = start()
		break
	}
	slot.pages = append(slot.pages, frame.HASEncodedPage{PageID: page.PageID, Octets: page.Encoded})
	if len(slot.pages) < slot.size {
		return nil, false
	}
	message, err := frame.RecoverHASMessage(slot.size, slot.pages)
	if err != nil {
		// Unreachable for the page IDs admitted above; drop the pages, not the process.
		s.countHASMessage("malformed")
		stream.slots[page.MessageID] = nil
		return nil, false
	}
	slot.message, slot.pages = message, nil
	return message, true
}

// hasReferenceTime places a message's time of hour on the calendar: it is the
// most recent instant with that second of the Galileo System Time hour at or
// before reception (ICD §7.7). A reference time just ahead of the station's
// clock is a clock that runs behind, not a message from an hour ago, so within
// hasClockAhead the current hour is kept.
func hasReferenceTime(received time.Time, toh int) time.Time {
	second := int(math.Floor(gpsTOW(received))) % 3600 // GST shares the GPS time of week
	age := second - toh
	if age < 0 {
		age += 3600
	}
	if age > 3600-int(hasClockAhead/time.Second) {
		age -= 3600
	}
	return time.Unix(received.Unix()-int64(age), 0)
}

// foldHASMessage reads a recovered message and replaces the blocks it
// carries. Called with hasMu held.
func (s *Store) foldHASMessage(f *ingest.RawFrame, message []byte, recv time.Time) {
	h := &s.has
	header, err := frame.ParseHASHeader(message)
	if err != nil {
		s.countHASMessage("malformed")
		return
	}
	ref := hasReferenceTime(f.Recv, header.TOH)
	var known *frame.HASMask
	if stored, ok := h.masks[header.MaskID]; ok && ref.Sub(stored.ref).Abs() <= hasMaskLifetime {
		known = stored.mask
	}
	m, err := frame.ParseHASMessage(message, known)
	if errors.Is(err, frame.ErrHASMaskUnknown) {
		// Corrections for satellites named by a mask this collector has not
		// received yet. The mask message follows within a minute.
		s.countHASMessage("mask_pending")
		return
	}
	if err != nil {
		s.countHASMessage("malformed")
		return
	}
	s.countHASMessage("decoded")
	if recv.After(h.lastMessage) {
		h.lastMessage = recv
	}
	block := func(validity int) hasBlock {
		return hasBlock{ref: ref, validity: time.Duration(validity) * time.Second, maskID: m.MaskID, iodSet: m.IODSetID}
	}
	if !ref.Before(h.latest.ref) {
		h.supersede(m.MaskID, m.IODSetID)
		h.latest = block(0)
	}
	if m.MaskBlock != nil {
		if stored, ok := h.masks[m.MaskID]; !ok || !ref.Before(stored.ref) {
			h.masks[m.MaskID] = hasMask{mask: m.MaskBlock, ref: ref}
		}
	}
	if m.MaskID != h.latest.maskID || m.IODSetID != h.latest.iodSet {
		// A message of a set the service has since moved on from, delivered
		// late by another station. Its mask is kept; its corrections are not.
		return
	}
	// Each block is replaced only by a message at least as new: two stations
	// deliver the same messages seconds apart, in either order.
	if m.Orbit && !ref.Before(h.orbit.ref) {
		h.orbit = block(m.OrbitValidity)
		clear(h.orbits)
		for _, o := range m.Orbits {
			h.orbits[hasSatellite{o.GNSS, o.SV}] = o
		}
	}
	if m.ClockFull && !ref.Before(h.clock.ref) {
		h.clock = block(m.ClockValidity)
		clear(h.clocks)
		for _, c := range m.Clocks {
			h.clocks[hasSatellite{c.GNSS, c.SV}] = hasClock{hasBlock: h.clock, correction: c}
		}
	}
	if m.ClockSubset {
		// A subset renews the clocks of the satellites it names and leaves the
		// others as the last full set gave them.
		subset := block(m.SubsetClockValidity)
		for _, c := range m.SubsetClocks {
			key := hasSatellite{c.GNSS, c.SV}
			if !ref.Before(h.clocks[key].ref) {
				h.clocks[key] = hasClock{hasBlock: subset, correction: c}
			}
		}
		if !ref.Before(h.clock.ref) {
			h.clock = subset
		}
	}
	if m.CodeBias && !ref.Before(h.codeBias.ref) {
		h.codeBias, h.codes = block(m.CodeBiasValidity), m.CodeBiases
	}
	if m.PhaseBias && !ref.Before(h.phaseBias.ref) {
		h.phaseBias, h.phases = block(m.PhaseBiasValidity), m.PhaseBiases
	}
}

// expireHAS drops what the service no longer needs and refreshes its gauges.
func (s *Store) expireHAS(now time.Time) {
	s.hasMu.Lock()
	defer s.hasMu.Unlock()
	h := &s.has
	for key, stream := range h.streams {
		if now.Sub(stream.lastSeen) > 2*hasMessageTimeout {
			delete(h.streams, key)
		}
	}
	for sv, relay := range h.relays {
		if now.Sub(relay.lastSeen) > hasRetain {
			delete(h.relays, sv)
		}
	}
	for id, stored := range h.masks {
		if now.Sub(stored.ref) > hasMaskLifetime {
			delete(h.masks, id)
		}
	}
	if !h.orbit.current(now) {
		clear(h.orbits)
	}
	for key, clock := range h.clocks {
		if !clock.current(now) {
			delete(h.clocks, key)
		}
	}
	if !h.codeBias.current(now) {
		h.codes = nil
	}
	if !h.phaseBias.current(now) {
		h.phases = nil
	}
	if s.projection {
		return
	}
	data, dummy := 0, 0
	for _, relay := range h.relays {
		switch {
		case now.Sub(relay.lastSeen) > hasRelayWindow:
		case !relay.lastData.IsZero() && now.Sub(relay.lastData) <= hasRelayWindow:
			data++
		default:
			dummy++
		}
	}
	metrics.HASRelays.WithLabelValues("data").Set(float64(data))
	metrics.HASRelays.WithLabelValues("dummy").Set(float64(dummy))
	orbits := map[gnss.GNSSID]int{gnss.GPS: 0, gnss.Galileo: 0}
	for key := range h.orbits {
		orbits[key.g]++
	}
	clocks := map[gnss.GNSSID]int{gnss.GPS: 0, gnss.Galileo: 0}
	for key := range h.clocks {
		clocks[key.g]++
	}
	for id, n := range orbits {
		metrics.HASCorrectedSatellites.WithLabelValues(id.String(), "orbit").Set(float64(n))
	}
	for id, n := range clocks {
		metrics.HASCorrectedSatellites.WithLabelValues(id.String(), "clock").Set(float64(n))
	}
	if !h.lastMessage.IsZero() {
		metrics.HASLastMessageTimestamp.Set(float64(h.lastMessage.Unix()))
	}
}

// HASFeed is the High Accuracy Service as the collector last received it
// (docs/OUTPUT.md §1.6). Ages are in seconds at the time the feed was built.
type HASFeed struct {
	// Status is the HAS Status of the newest data page: operational, test,
	// do_not_use or reserved. do_not_use holds for a minute after its last page.
	Status       string `json:"status"`
	LastPage     int64  `json:"last_page"`
	LastPageS    int    `json:"last_page_s"`
	LastMessage  *int64 `json:"last_message,omitempty"`
	LastMessageS *int   `json:"last_message_s,omitempty"`
	// Relays are the Galileo satellites heard on E6-B in the last five minutes.
	Relays map[string]HASRelay `json:"relays"`
	// MaskID and IODSetID are those of the newest decoded message. Every
	// correction served belongs to that mask, and every orbit and clock
	// correction to that set of reference issues of data.
	MaskID    *int      `json:"mask_id,omitempty"`
	IODSetID  *int      `json:"iod_set_id,omitempty"`
	Orbit     *HASBlock `json:"orbit,omitempty"`
	Clock     *HASBlock `json:"clock,omitempty"`
	CodeBias  *HASBlock `json:"code_bias,omitempty"`
	PhaseBias *HASBlock `json:"phase_bias,omitempty"`
	// Systems describes the newest message's mask, when it has been received.
	Systems    []HASSystem             `json:"systems"`
	Satellites map[string]HASSatellite `json:"satellites"`
}

// HASRelay is one Galileo satellite's E6-B transmission.
type HASRelay struct {
	SvID      int `json:"svid"`
	LastSeenS int `json:"last_seen_s"`
	// Data is true when the satellite sent HAS data in the window and false
	// when every page was a dummy page.
	Data      bool   `json:"data"`
	LastDataS *int   `json:"last_data_s,omitempty"`
	Status    string `json:"status,omitempty"`
}

// HASBlock places one block of corrections in time. A block is served only
// while it is valid: from Time for ValidityS seconds.
type HASBlock struct {
	Time      int64 `json:"time"`
	AgeS      int   `json:"age_s"`
	ValidityS int   `json:"validity_s"`
	MaskID    int   `json:"mask_id"`
	IODSetID  int   `json:"iod_set_id"`
}

// HASSystem is one constellation of a mask.
type HASSystem struct {
	GnssID     int      `json:"gnssid"`
	Satellites int      `json:"satellites"`
	Signals    []string `json:"signals"`
	NavMessage int      `json:"nav_message"`
}

// HASSatellite is one satellite's current corrections. A value is absent when
// its block is not current or the service sent it as not available.
type HASSatellite struct {
	GnssID int `json:"gnssid"`
	SvID   int `json:"svid"`
	// IODRef is the issue of data of the broadcast navigation message the
	// orbit and clock corrections apply to.
	IODRef      *int     `json:"iod_ref,omitempty"`
	OrbitState  string   `json:"orbit_state,omitempty"` // ok or not_available
	RadialM     *float64 `json:"radial_m,omitempty"`
	InTrackM    *float64 `json:"in_track_m,omitempty"`
	CrossTrackM *float64 `json:"cross_track_m,omitempty"`
	ClockState  string   `json:"clock_state,omitempty"` // ok, not_available or do_not_use
	ClockM      *float64 `json:"clock_m,omitempty"`
	// CodeBiasM and PhaseBiasCycles are keyed by the ICD's signal name.
	CodeBiasM          map[string]float64 `json:"code_bias_m,omitempty"`
	PhaseBiasCycles    map[string]float64 `json:"phase_bias_cycles,omitempty"`
	PhaseDiscontinuity map[string]int     `json:"phase_discontinuity,omitempty"`
}

func hasFeedBlock(b hasBlock, now time.Time) *HASBlock {
	if !b.current(now) {
		return nil
	}
	return &HASBlock{Time: b.ref.Unix(), AgeS: int(now.Sub(b.ref).Seconds()), ValidityS: int(b.validity.Seconds()),
		MaskID: b.maskID, IODSetID: b.iodSet}
}

// hasRound removes the binary residue of a scaled integer: v is a multiple of
// 10^-digits or coarser.
func hasRound(v float64, digits int) *float64 {
	scale := math.Pow10(digits)
	r := math.Round(v*scale) / scale
	return &r
}

func hasSatelliteName(id gnss.GNSSID, sv int) string {
	return fmt.Sprintf("%c%02d", id.Letter(), sv)
}

// FeedHAS builds the has feed as of now, or nil when no E6-B data page has
// been received in the last day.
func (s *Store) FeedHAS(now time.Time) *HASFeed {
	s.hasMu.Lock()
	defer s.hasMu.Unlock()
	h := &s.has
	if h.lastPage.IsZero() || now.Sub(h.lastPage) > hasRetain {
		return nil
	}
	feed := &HASFeed{
		Status:     h.lastStatus.String(),
		LastPage:   h.lastPage.Unix(),
		LastPageS:  int(now.Sub(h.lastPage).Seconds()),
		Relays:     make(map[string]HASRelay),
		Systems:    []HASSystem{},
		Satellites: make(map[string]HASSatellite),
	}
	if !h.doNotUseAt.IsZero() && now.Sub(h.doNotUseAt) < hasDoNotUseHold {
		feed.Status = frame.HASStatusDoNotUse.String()
	}
	if !h.lastMessage.IsZero() {
		at, age := h.lastMessage.Unix(), int(now.Sub(h.lastMessage).Seconds())
		feed.LastMessage, feed.LastMessageS = &at, &age
	}
	for sv, relay := range h.relays {
		if now.Sub(relay.lastSeen) > hasRelayWindow {
			continue
		}
		entry := HASRelay{SvID: sv, LastSeenS: int(now.Sub(relay.lastSeen).Seconds())}
		if !relay.lastData.IsZero() && now.Sub(relay.lastData) <= hasRelayWindow {
			age := int(now.Sub(relay.lastData).Seconds())
			entry.Data, entry.LastDataS, entry.Status = true, &age, relay.status.String()
		}
		feed.Relays[hasSatelliteName(gnss.Galileo, sv)] = entry
	}
	if h.latest.ref.IsZero() {
		return feed
	}
	maskID, iodSet := h.latest.maskID, h.latest.iodSet
	feed.MaskID, feed.IODSetID = &maskID, &iodSet
	if stored, ok := h.masks[maskID]; ok && now.Sub(stored.ref) <= hasMaskLifetime {
		for i := range stored.mask.Systems {
			system := &stored.mask.Systems[i]
			entry := HASSystem{GnssID: int(system.GNSS), Satellites: len(system.Satellites),
				Signals: make([]string, 0, len(system.Signals)), NavMessage: system.NavMessage}
			for _, signal := range system.Signals {
				entry.Signals = append(entry.Signals, hasSignalLabel(system.GNSS, signal))
			}
			feed.Systems = append(feed.Systems, entry)
		}
	}
	satellite := func(id gnss.GNSSID, sv int) HASSatellite {
		entry, ok := feed.Satellites[hasSatelliteName(id, sv)]
		if !ok {
			entry = HASSatellite{GnssID: int(id), SvID: sv}
		}
		return entry
	}
	if feed.Orbit = hasFeedBlock(h.orbit, now); feed.Orbit != nil {
		for key, o := range h.orbits {
			entry := satellite(key.g, key.sv)
			iod := o.IODRef
			entry.IODRef, entry.OrbitState = &iod, "not_available"
			if o.Available {
				entry.OrbitState = "ok"
				entry.RadialM, entry.InTrackM, entry.CrossTrackM = hasRound(o.Radial, 4), hasRound(o.InTrack, 3), hasRound(o.CrossTrack, 3)
			}
			feed.Satellites[hasSatelliteName(key.g, key.sv)] = entry
		}
	}
	if feed.Clock = hasFeedBlock(h.clock, now); feed.Clock != nil {
		for key, c := range h.clocks {
			if !c.current(now) {
				continue
			}
			entry := satellite(key.g, key.sv)
			switch c.correction.State {
			case frame.HASClockNotAvailable:
				entry.ClockState = "not_available"
			case frame.HASClockDoNotUse:
				entry.ClockState = "do_not_use"
			default:
				entry.ClockState, entry.ClockM = "ok", hasRound(c.correction.Correction, 4)
			}
			feed.Satellites[hasSatelliteName(key.g, key.sv)] = entry
		}
	}
	if feed.CodeBias = hasFeedBlock(h.codeBias, now); feed.CodeBias != nil {
		for _, b := range h.codes {
			if !b.Available {
				continue
			}
			entry := satellite(b.GNSS, b.SV)
			if entry.CodeBiasM == nil {
				entry.CodeBiasM = make(map[string]float64)
			}
			entry.CodeBiasM[hasSignalLabel(b.GNSS, b.Signal)] = *hasRound(b.Bias, 2)
			feed.Satellites[hasSatelliteName(b.GNSS, b.SV)] = entry
		}
	}
	if feed.PhaseBias = hasFeedBlock(h.phaseBias, now); feed.PhaseBias != nil {
		for _, b := range h.phases {
			if !b.Available {
				continue
			}
			entry := satellite(b.GNSS, b.SV)
			if entry.PhaseBiasCycles == nil {
				entry.PhaseBiasCycles, entry.PhaseDiscontinuity = make(map[string]float64), make(map[string]int)
			}
			label := hasSignalLabel(b.GNSS, b.Signal)
			entry.PhaseBiasCycles[label], entry.PhaseDiscontinuity[label] = *hasRound(b.Bias, 2), b.Discontinuity
			feed.Satellites[hasSatelliteName(b.GNSS, b.SV)] = entry
		}
	}
	return feed
}

// hasSignalLabel names a mask's signal, or numbers one the ICD reserves.
func hasSignalLabel(id gnss.GNSSID, index int) string {
	if name := frame.HASSignalName(id, index); name != "" {
		return name
	}
	return fmt.Sprintf("signal %d", index)
}
