package state

import (
	"bytes"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

// QZSS L1S (docs/OUTPUT.md §1.7; IS-QZSS-L1S-009, IS-QZSS-DCR-017, IS-QZSS-DCX-004).
//
// Each QZSS satellite sends one 250-bit message a second on L1S. Two services
// share them: the Sub-meter Level Augmentation Service (SLAS), which is
// differential corrections from monitoring stations in Japan, and the
// disaster and crisis reports.
//
// The augmentation messages are kept per satellite. A message says nothing of
// when it was made or which messages belong with it beyond two two-bit issue
// numbers, and a receiver is to take all of them from one satellite (ICD
// §5.5.1), so a set is never put together from two. The feed serves the set of
// one satellite. Two stations hearing one satellite hear the same messages,
// and the newer one is kept.
//
// A report is the same message sent again and again, by every satellite that
// relays it, so reports are kept once each for the whole service.

const (
	// l1sSignal is the receiver's signal number for L1S. A satellite's row is J##@1.
	l1sSignal = 1

	// l1sTestHold is how long a satellite's messages are set aside after it
	// sends a type 0: "the receiver should delete all SLAS messages of the QZS
	// in the past, and SLAS messages of the QZS for the subsequent 60 seconds
	// must also not be used" (ICD §4.1.2.3).
	l1sTestHold = 60 * time.Second

	// The validity periods of ICD Table 4.1.1-2.
	slasStationValidity    = 24 * time.Hour
	slasMaskValidity       = 60 * time.Second
	slasIssueValidity      = 60 * time.Second
	slasCorrectionValidity = 60 * time.Second
	slasHealthValidity     = 30 * time.Second

	// l1sRelayWindow is how recently a satellite must have sent a message to
	// be listed as relaying, and a report to count as being relayed: the
	// staleness bound the station feeds share.
	l1sRelayWindow = rfStaleAfter

	// l1sRetain is how long a satellite and a report stay in RAM and in the
	// feed after they were last heard, so a gap in reception reads as an old
	// timestamp, not as a service that was never heard.
	l1sRetain = 24 * time.Hour

	// l1sReportLimit bounds the reports kept, and l1sReportFeedLimit those
	// served. An earthquake warning is revised many times in a few minutes;
	// the least recently relayed reports go first.
	l1sReportLimit     = 256
	l1sReportFeedLimit = 64
)

type slasStationState struct {
	station frame.SLASStation
	at      time.Time
}

type slasCorrectionState struct {
	correction *frame.SLASCorrection
	at         time.Time
}

// slasState is the augmentation messages of one satellite. Every time is when
// a station received the message.
type slasState struct {
	stations    map[int]slasStationState
	mask        *frame.SLASMask
	maskAt      time.Time
	issue       *frame.SLASIssue
	issueAt     time.Time
	corrections map[int]slasCorrectionState
	unhealthy   []frame.SLASSatellite
	healthAt    time.Time
}

func newSLASState() slasState {
	return slasState{stations: make(map[int]slasStationState), corrections: make(map[int]slasCorrectionState)}
}

type l1sRelay struct {
	lastSeen       time.Time
	lastType       int
	testAt         time.Time // the newest type 0
	slasAt         time.Time // the newest augmentation message taken
	reportAt       time.Time
	dcxAt          time.Time
	dcxDesignation frame.DCXDesignation
	dcxNull        bool
	slas           slasState
}

// testing reports whether the satellite's messages observed at are set aside:
// a type 0 discards what came before it and what follows for the hold.
func (r *l1sRelay) testing(at time.Time) bool {
	return !r.testAt.IsZero() && at.Sub(r.testAt) < l1sTestHold
}

type l1sReport struct {
	message *frame.QZSSL1S // newest transmission, including its reserved and designation bits
	first   time.Time
	last    time.Time
	relays  map[int]time.Time
}

type l1sReports map[[27]byte]*l1sReport

type l1sService struct {
	relays      map[int]*l1sRelay
	reports     l1sReports
	dcx         l1sReports
	lastMessage time.Time
}

func newL1SService() l1sService {
	return l1sService{relays: make(map[int]*l1sRelay), reports: make(l1sReports), dcx: make(l1sReports)}
}

func l1sTypeLabel(messageType int) string {
	switch messageType {
	case frame.L1STypeTest:
		return "test"
	case frame.L1STypeDCReport:
		return "dc_report"
	case frame.L1STypeDCX:
		return "dcx"
	case frame.L1STypeStations:
		return "stations"
	case frame.L1STypeMask:
		return "mask"
	case frame.L1STypeIssue:
		return "issue"
	case frame.L1STypeCorrection:
		return "correction"
	case frame.L1STypeHealth:
		return "health"
	case frame.L1STypeNull:
		return "null"
	}
	return "other"
}

// applyQZSSL1S decodes one L1S message. A message that passes its CRC is the
// station's reception of that satellite's L1S signal whatever it carries.
func (s *Store) applyQZSSL1S(f *ingest.RawFrame) {
	m, err := frame.DecodeQZSSL1S(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindL1S, err)
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "l1s").Inc()
		metrics.L1SMessagesTotal.WithLabelValues(l1sTypeLabel(m.Type)).Inc()
	}
	recv := f.LocalRecv()
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
		s.recordReception(f.GnssID, f.SvID, l1sSignal, f.Source, f.ObservationTime())
	}
	// Every age here is that of the observation: a message a station held in
	// its spool is as old as when it was received, not as when it was
	// delivered. The messages carry no time of their own and are valid for a
	// minute or less, so one whose reception time is unknown says nothing of
	// what the satellite is sending now.
	at := f.ObservationTime()
	if at.IsZero() {
		return
	}

	s.l1sMu.Lock()
	defer s.l1sMu.Unlock()
	h := &s.l1s
	relay := h.relays[f.SvID]
	if relay == nil {
		relay = &l1sRelay{slas: newSLASState()}
		h.relays[f.SvID] = relay
	}
	if !at.Before(relay.lastSeen) {
		relay.lastSeen, relay.lastType = at, m.Type
	}
	if at.After(h.lastMessage) {
		h.lastMessage = at
	}
	if m.Type == frame.L1STypeTest {
		if at.After(relay.testAt) {
			relay.testAt = at
		}
		relay.slas.discardBefore(at.Add(l1sTestHold))
		return
	}
	// Nothing is taken from a satellite in test mode: its messages before the
	// type 0 are discarded with it and those of the hold are not used.
	if relay.testing(at) {
		return
	}
	switch m.Type {
	case frame.L1STypeDCReport:
		if at.After(relay.reportAt) {
			relay.reportAt = at
		}
		h.reports.fold(f.SvID, m, at)
	case frame.L1STypeDCX:
		null := m.IsDCXNull()
		if !at.Before(relay.dcxAt) {
			relay.dcxAt, relay.dcxDesignation, relay.dcxNull = at, *m.DCXDesignation(), null
		}
		if m.HasDCXReport() {
			h.dcx.fold(f.SvID, m, at)
		}
	case frame.L1STypeStations, frame.L1STypeMask, frame.L1STypeIssue, frame.L1STypeCorrection, frame.L1STypeHealth:
		if at.After(relay.slasAt) {
			relay.slasAt = at
		}
		relay.slas.fold(m, at)
	}
}

// discardBefore drops every message received before cutoff: those a type 0
// sets aside, when it arrives after them.
func (a *slasState) discardBefore(cutoff time.Time) {
	for code, station := range a.stations {
		if station.at.Before(cutoff) {
			delete(a.stations, code)
		}
	}
	for code, c := range a.corrections {
		if c.at.Before(cutoff) {
			delete(a.corrections, code)
		}
	}
	if a.maskAt.Before(cutoff) {
		a.mask, a.maskAt = nil, time.Time{}
	}
	if a.issueAt.Before(cutoff) {
		a.issue, a.issueAt = nil, time.Time{}
	}
	if a.healthAt.Before(cutoff) {
		a.unhealthy, a.healthAt = nil, time.Time{}
	}
}

// fold keeps an augmentation message unless a newer one of its kind is held.
func (a *slasState) fold(m *frame.QZSSL1S, at time.Time) {
	switch m.Type {
	case frame.L1STypeStations:
		for _, station := range m.Stations {
			if !at.Before(a.stations[station.Code].at) {
				a.stations[station.Code] = slasStationState{station: station, at: at}
			}
		}
	case frame.L1STypeMask:
		if !at.Before(a.maskAt) {
			a.mask, a.maskAt = m.Mask, at
		}
	case frame.L1STypeIssue:
		if !at.Before(a.issueAt) {
			a.issue, a.issueAt = m.Issue, at
		}
	case frame.L1STypeCorrection:
		if !at.Before(a.corrections[m.Correction.Station].at) {
			a.corrections[m.Correction.Station] = slasCorrectionState{correction: m.Correction, at: at}
		}
	case frame.L1STypeHealth:
		if !at.Before(a.healthAt) {
			a.unhealthy, a.healthAt = m.Unhealthy, at
		}
	}
}

// fold records one transmission of a JMA or DCX report.
func (reports l1sReports) fold(sv int, m *frame.QZSSL1S, at time.Time) {
	key := m.ReportContent()
	report := reports[key]
	if report == nil {
		if len(reports) >= l1sReportLimit && !reports.makeRoom(key, at) {
			return
		}
		report = &l1sReport{first: at, last: at, message: m, relays: make(map[int]time.Time)}
		reports[key] = report
	}
	if at.Before(report.first) {
		report.first = at
	}
	if !at.Before(report.last) {
		report.last, report.message = at, m
	}
	if at.After(report.relays[sv]) {
		report.relays[sv] = at
	}
}

// makeRoom retains the most recently seen reports even when a station replays
// an older spool. Equal timestamps use the content key as a stable tie-breaker.
func (reports l1sReports) makeRoom(key [27]byte, at time.Time) bool {
	oldest, oldestAt := key, at
	for candidate, report := range reports {
		if report.last.Before(oldestAt) || (report.last.Equal(oldestAt) && bytes.Compare(candidate[:], oldest[:]) > 0) {
			oldest, oldestAt = candidate, report.last
		}
	}
	if oldest == key {
		return false
	}
	delete(reports, oldest)
	return true
}

// expireL1S drops satellites and reports unheard for l1sRetain and refreshes
// the service gauges.
func (s *Store) expireL1S(now time.Time) {
	s.l1sMu.Lock()
	defer s.l1sMu.Unlock()
	h := &s.l1s
	for sv, relay := range h.relays {
		if now.Sub(relay.lastSeen) > l1sRetain {
			delete(h.relays, sv)
			continue
		}
		for code, station := range relay.slas.stations {
			if now.Sub(station.at) > slasStationValidity {
				delete(relay.slas.stations, code)
			}
		}
		for code, c := range relay.slas.corrections {
			if now.Sub(c.at) > slasCorrectionValidity {
				delete(relay.slas.corrections, code)
			}
		}
	}
	for _, reports := range []l1sReports{h.reports, h.dcx} {
		for key, report := range reports {
			if now.Sub(report.last) > l1sRetain {
				delete(reports, key)
			}
		}
	}
	if s.projection {
		return
	}
	normal, test := 0, 0
	for _, relay := range h.relays {
		switch {
		case now.Sub(relay.lastSeen) > l1sRelayWindow:
		case relay.testing(now):
			test++
		default:
			normal++
		}
	}
	metrics.L1SRelays.WithLabelValues("normal").Set(float64(normal))
	metrics.L1SRelays.WithLabelValues("test").Set(float64(test))
	reports := map[string]int{"maximum_priority": 0, "priority": 0, "regular": 0, "training_test": 0, "reserved": 0}
	for _, report := range h.reports {
		if now.Sub(report.last) <= l1sRelayWindow {
			reports[report.message.Report.ClassificationName()]++
		}
	}
	for classification, n := range reports {
		metrics.L1SReports.WithLabelValues(classification).Set(float64(n))
	}
	augmented := map[gnss.GNSSID]int{gnss.GPS: 0, gnss.QZSS: 0, gnss.GLONASS: 0, gnss.Galileo: 0, gnss.BeiDou: 0}
	if _, relay := h.slasSource(now); relay != nil {
		for _, satellite := range relay.slas.mask.Satellites {
			augmented[satellite.GNSS]++
		}
	}
	for id, n := range augmented {
		metrics.L1SSLASSatellites.WithLabelValues(id.String()).Set(float64(n))
	}
}

// slasSource picks the satellite whose augmentation set is served: one that is
// not in test mode and holds a current mask, the newest such mask winning and
// the lower satellite number breaking a tie.
func (h *l1sService) slasSource(now time.Time) (int, *l1sRelay) {
	var sv int
	var source *l1sRelay
	for candidate, relay := range h.relays {
		a := &relay.slas
		if a.mask == nil || now.Sub(a.maskAt) > slasMaskValidity || relay.testing(now) {
			continue
		}
		if source == nil || a.maskAt.After(source.slas.maskAt) || (a.maskAt.Equal(source.slas.maskAt) && candidate < sv) {
			sv, source = candidate, relay
		}
	}
	return sv, source
}

// L1SFeed is the l1s feed: what the QZSS satellites relay on L1S.
type L1SFeed struct {
	LastMessage  int64 `json:"last_message"`
	LastMessageS int   `json:"last_message_s"`
	// Relays are the satellites heard on L1S in the last five minutes, by name.
	Relays map[string]L1SRelay `json:"relays"`
	// SLAS is the augmentation set of one satellite, or null when no satellite
	// has a current PRN mask.
	SLAS *SLASFeed `json:"slas"`
	// Reports are the disaster and crisis reports relayed in the last day,
	// the most recently relayed first.
	Reports   []DCReport `json:"reports"`
	DCX       []DCXEntry `json:"dcx"`
	DCXSource string     `json:"dcx_source"`
	// ReportTerms are the terms the reports are passed on under, which
	// require that they be shown with them (l1s_terms.go).
	ReportTerms *DCReportTerms `json:"report_terms"`
}

// L1SRelay is one QZSS satellite's L1S transmission.
type L1SRelay struct {
	SvID      int `json:"svid"`
	LastSeenS int `json:"last_seen_s"`
	LastType  int `json:"last_type"`
	// TestMode is true for a minute after the satellite sends a type 0. Its
	// messages are counted in that time and nothing is taken from them.
	TestMode       bool                  `json:"test_mode"`
	SLASAgeS       *int                  `json:"slas_s,omitempty"`
	DCReportAge    *int                  `json:"dc_report_s,omitempty"`
	DCXAge         *int                  `json:"dcx_s,omitempty"`
	DCXDesignation *frame.DCXDesignation `json:"dcx_designation,omitempty"`
	DCXNull        *bool                 `json:"dcx_null,omitempty"`
}

// SLASFeed is the augmentation set of the satellite it names. A part is served
// only inside the validity period of the message that carries it.
type SLASFeed struct {
	Satellite string `json:"satellite"`
	// IODP is the issue of the PRN mask; the other messages are read against
	// the mask only when they carry the same one.
	IODP     int  `json:"iodp"`
	IODI     *int `json:"iodi,omitempty"`
	MaskAgeS int  `json:"mask_age_s"`
	// Satellites are those of the mask, by name.
	Satellites map[string]SLASSatelliteEntry `json:"satellites"`
	// Stations are the monitoring stations, by code.
	Stations map[string]SLASStationEntry `json:"stations"`
}

// SLASSatelliteEntry is one satellite of the PRN mask.
type SLASSatelliteEntry struct {
	GnssID int `json:"gnssid"`
	SvID   int `json:"svid"`
	// Augmented and IOD come from the issue message: whether the satellite can
	// be augmented now, and the issue of the ephemeris its corrections apply to.
	Augmented *bool `json:"augmented,omitempty"`
	IOD       *int  `json:"iod,omitempty"`
	// Unhealthy is set when a current health message flags the satellite.
	Unhealthy bool `json:"unhealthy,omitempty"`
}

// SLASStationEntry is one monitoring station.
type SLASStationEntry struct {
	Code int    `json:"code"`
	Name string `json:"name,omitempty"`
	// The location is the one the station broadcasts.
	Lat     *float64 `json:"lat,omitempty"`
	Lon     *float64 `json:"lon,omitempty"`
	HeightM *float64 `json:"height_m,omitempty"`
	// Healthy, AgeS and IODI describe the station's current correction
	// message. Corrections are listed for a healthy station only.
	Healthy *bool `json:"healthy,omitempty"`
	AgeS    *int  `json:"age_s,omitempty"`
	IODI    *int  `json:"iodi,omitempty"`
	// CorrectionsM are the pseudorange corrections in metres, by satellite.
	CorrectionsM map[string]float64 `json:"corrections_m,omitempty"`
	// Excluded are the satellites the station sent as not to be used.
	Excluded []string `json:"excluded,omitempty"`
}

// DCReport is one disaster and crisis report, identified by its content.
type DCReport struct {
	Classification     string `json:"classification"`
	ClassificationCode int    `json:"classification_code"`
	Category           string `json:"category"`
	CategoryCode       int    `json:"category_code"`
	InfoType           string `json:"info_type"`
	// Issued is the report's own time of issue. The message gives it without a
	// year, which is taken to be the one that puts it nearest its reception;
	// absent when the fields are no date.
	Issued   *int64              `json:"issued,omitempty"`
	Version  int                 `json:"version"`
	Body     *frame.DCReportBody `json:"body,omitempty"`
	Headline string              `json:"headline,omitempty"` // complete Nankai text, on page one
	ReportReception
}

type DCXEntry struct {
	*frame.DCXReport
	ReportReception
}

// ReportReception identifies the newest transmission and its relay satellites.
type ReportReception struct {
	FirstSeen int64    `json:"first_seen"`
	LastSeen  int64    `json:"last_seen"`
	LastSeenS int      `json:"last_seen_s"`
	Relays    []string `json:"relays"`
	// Data is the 212-bit data field of the newest transmission, in hex.
	Data string `json:"data"`
}

// l1sIssued resolves a report's month, day, hour and minute (UTC) to an
// instant: the year that puts it nearest to when the report was received.
func l1sIssued(r frame.QZSSDCReport, received time.Time) (time.Time, bool) {
	var best time.Time
	found := false
	for year := received.UTC().Year() - 1; year <= received.UTC().Year()+1; year++ {
		t := time.Date(year, time.Month(r.Month), r.Day, r.Hour, r.Minute, 0, 0, time.UTC)
		// time.Date normalizes a date that does not exist; such fields are no date.
		if int(t.Month()) != r.Month || t.Day() != r.Day || t.Hour() != r.Hour || t.Minute() != r.Minute {
			continue
		}
		if !found || t.Sub(received).Abs() < best.Sub(received).Abs() {
			best, found = t, true
		}
	}
	return best, found
}

func l1sAge(now, at time.Time) *int {
	if at.IsZero() {
		return nil
	}
	age := int(now.Sub(at).Seconds())
	return &age
}

// FeedL1S builds the l1s feed as of now, or nil when no L1S message has been
// received in the last day.
func (s *Store) FeedL1S(now time.Time) *L1SFeed {
	s.l1sMu.Lock()
	defer s.l1sMu.Unlock()
	h := &s.l1s
	if h.lastMessage.IsZero() || now.Sub(h.lastMessage) > l1sRetain {
		return nil
	}
	feed := &L1SFeed{
		LastMessage:  h.lastMessage.Unix(),
		LastMessageS: int(now.Sub(h.lastMessage).Seconds()),
		Relays:       make(map[string]L1SRelay),
		Reports:      []DCReport{},
		DCX:          []DCXEntry{},
		DCXSource:    "IS-QZSS-DCX-004, Cabinet Office, Government of Japan. Source: Common Alert Message Format Specification. © European Union/Japan Cabinet Office, 2026.",
		ReportTerms:  dcReportTermsCopy(),
	}
	for sv, relay := range h.relays {
		if now.Sub(relay.lastSeen) > l1sRelayWindow {
			continue
		}
		entry := L1SRelay{
			SvID: sv, LastSeenS: int(now.Sub(relay.lastSeen).Seconds()), LastType: relay.lastType,
			TestMode: relay.testing(now), SLASAgeS: l1sAge(now, relay.slasAt),
			DCReportAge: l1sAge(now, relay.reportAt), DCXAge: l1sAge(now, relay.dcxAt),
		}
		if !relay.dcxAt.IsZero() {
			designation, null := relay.dcxDesignation, relay.dcxNull
			entry.DCXDesignation, entry.DCXNull = &designation, &null
		}
		feed.Relays[hasSatelliteName(gnss.QZSS, sv)] = entry
	}
	if sv, relay := h.slasSource(now); relay != nil {
		feed.SLAS = relay.slas.feed(sv, now)
	}

	for _, report := range h.reports.recent(now) {
		header := report.message.Report
		entry := DCReport{
			Classification: header.ClassificationName(), ClassificationCode: header.Classification,
			Category: header.CategoryName(), CategoryCode: header.Category, InfoType: header.InfoTypeName(), Version: header.Version,
			Body: report.message.ReportBody(), ReportReception: report.reception(now),
		}
		if issued, ok := l1sIssued(*header, report.first); ok {
			unix := issued.Unix()
			entry.Issued = &unix
		}
		feed.Reports = append(feed.Reports, entry)
	}
	assembleL1SHeadlines(feed.Reports)
	for _, report := range h.dcx.recent(now) {
		feed.DCX = append(feed.DCX, DCXEntry{DCXReport: report.message.DCXMessage(), ReportReception: report.reception(now)})
	}
	return feed
}

// assembleL1SHeadlines joins Nankai headline pages from the same issued report.
// A missing or conflicting page leaves the individual wire fragments available.
func assembleL1SHeadlines(reports []DCReport) {
	type identity struct {
		issued int64
		class  int
		info   string
		serial uint64
	}
	type headline struct {
		first    *DCReport
		total    int
		pages    map[int]string
		conflict bool
	}
	sets := make(map[identity]*headline)
	for i := range reports {
		r := &reports[i]
		if r.Issued == nil || r.Body == nil || r.Body.Page == nil {
			continue
		}
		page := r.Body.Page
		if page.Number < 1 || page.Number > page.Total {
			continue
		}
		key := identity{*r.Issued, r.ClassificationCode, r.InfoType, r.Body.Serial.Code}
		h := sets[key]
		if h == nil {
			h = &headline{total: page.Total, pages: make(map[int]string)}
			sets[key] = h
		}
		old, exists := h.pages[page.Number]
		if h.total != page.Total || (exists && old != page.Bytes) {
			h.conflict = true
		}
		h.pages[page.Number] = page.Bytes
		if page.Number == 1 {
			h.first = r
		}
	}
	for _, h := range sets {
		if h.conflict || h.first == nil || len(h.pages) != h.total {
			continue
		}
		var fragments strings.Builder
		for n := 1; n <= h.total; n++ {
			fragments.WriteString(h.pages[n])
		}
		raw, err := hex.DecodeString(fragments.String())
		if err == nil && utf8.Valid(raw) {
			h.first.Headline = string(raw)
		}
	}
}

func (reports l1sReports) recent(now time.Time) []*l1sReport {
	out := make([]*l1sReport, 0, len(reports))
	for _, report := range reports {
		if now.Sub(report.last) <= l1sRetain {
			out = append(out, report)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.last.Equal(b.last) {
			return a.last.After(b.last)
		}
		return bytes.Compare(a.message.Data[:], b.message.Data[:]) < 0
	})
	if len(out) > l1sReportFeedLimit {
		out = out[:l1sReportFeedLimit]
	}
	return out
}

func (r *l1sReport) reception(now time.Time) ReportReception {
	entry := ReportReception{
		FirstSeen: r.first.Unix(), LastSeen: r.last.Unix(), LastSeenS: int(now.Sub(r.last).Seconds()),
		Data: hex.EncodeToString(r.message.Data[:]), Relays: make([]string, 0, len(r.relays)),
	}
	for sv := range r.relays {
		entry.Relays = append(entry.Relays, hasSatelliteName(gnss.QZSS, sv))
	}
	sort.Strings(entry.Relays)
	return entry
}

// feed resolves one satellite's messages against its PRN mask. A message is
// read against the mask only when it carries the mask's IODP and selects no
// satellite the mask does not have.
func (a *slasState) feed(sv int, now time.Time) *SLASFeed {
	mask := a.mask
	out := &SLASFeed{
		Satellite: hasSatelliteName(gnss.QZSS, sv), IODP: mask.IODP, MaskAgeS: int(now.Sub(a.maskAt).Seconds()),
		Satellites: make(map[string]SLASSatelliteEntry, len(mask.Satellites)),
		Stations:   make(map[string]SLASStationEntry),
	}
	names := make([]string, len(mask.Satellites))
	entries := make([]SLASSatelliteEntry, len(mask.Satellites))
	for i, satellite := range mask.Satellites {
		names[i] = hasSatelliteName(satellite.GNSS, satellite.SV)
		entries[i] = SLASSatelliteEntry{GnssID: int(satellite.GNSS), SvID: satellite.SV}
	}
	// within reports whether a 23-bit selection names only satellites of the mask.
	within := func(selected [frame.SLASMaxSatellites]bool) bool {
		for i := len(mask.Satellites); i < len(selected); i++ {
			if selected[i] {
				return false
			}
		}
		return true
	}
	if issue := a.issue; issue != nil && issue.IODP == mask.IODP && now.Sub(a.issueAt) <= slasIssueValidity && within(issue.Selected) {
		iodi := issue.IODI
		out.IODI = &iodi
		next := 0
		for i := range entries {
			augmented := issue.Selected[i]
			entries[i].Augmented = &augmented
			if augmented {
				iod := issue.IOD[next]
				entries[i].IOD = &iod
				next++
			}
		}
	}
	if !a.healthAt.IsZero() && now.Sub(a.healthAt) <= slasHealthValidity {
		for _, unhealthy := range a.unhealthy {
			for i, satellite := range mask.Satellites {
				if satellite == unhealthy {
					entries[i].Unhealthy = true
				}
			}
		}
	}
	for i, name := range names {
		out.Satellites[name] = entries[i]
	}

	station := func(code int) SLASStationEntry {
		entry, ok := out.Stations[strconv.Itoa(code)]
		if !ok {
			entry = SLASStationEntry{Code: code, Name: frame.SLASStationName(code)}
		}
		return entry
	}
	for code, known := range a.stations {
		if now.Sub(known.at) > slasStationValidity {
			continue
		}
		entry := station(code)
		lat, lon, height := known.station.Latitude, known.station.Longitude, known.station.Height
		entry.Lat, entry.Lon, entry.HeightM = &lat, &lon, &height
		out.Stations[strconv.Itoa(code)] = entry
	}
	for code, held := range a.corrections {
		c := held.correction
		if now.Sub(held.at) > slasCorrectionValidity || c.IODP != mask.IODP || !within(c.Selected) {
			continue
		}
		entry := station(code)
		healthy, iodi := !c.StationUnhealthy, c.IODI
		entry.Healthy, entry.AgeS, entry.IODI = &healthy, l1sAge(now, held.at), &iodi
		if healthy {
			entry.CorrectionsM = make(map[string]float64, c.Count)
			next := 0
			for i := range mask.Satellites {
				if !c.Selected[i] {
					continue
				}
				if c.DoNotUse[next] {
					entry.Excluded = append(entry.Excluded, names[i])
				} else {
					entry.CorrectionsM[names[i]] = c.PRC[next]
				}
				next++
			}
			sort.Strings(entry.Excluded)
		}
		out.Stations[strconv.Itoa(code)] = entry
	}
	return out
}
