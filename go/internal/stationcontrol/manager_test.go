package stationcontrol

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/navlistener/internal/controlauth"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/reception"
)

func fixture(now time.Time) (*Manager, identity.ObserverContext) {
	digest := sha256.Sum256([]byte("control-test"))
	c := reception.Config{OperatorTokenSHA256: hex.EncodeToString(digest[:]), Stations: []reception.Site{{Observer: "edge"}}}
	m := New(c, func(_ identity.ObserverContext, _ reception.Site, at time.Time) reception.Expectation {
		e := reception.Expectation{ID: uint64(at.Unix()), Issued: at.Unix(), RadiusM: 1000, AlarmSeconds: 5, ClearSeconds: 5, MinExpected: 4, MinMissing: 3, MissingPercent: 50}
		for sv := uint8(1); sv <= 12; sv++ {
			e.Entries = append(e.Entries, reception.Entry{GNSS: 0, SV: sv, Signal: reception.Satellite, Slots: 31})
		}
		return e
	})
	cx := identity.ObserverContext{ObserverID: "edge"}
	m.BeginSession(cx, "session", 2)
	m.Pending(cx, "session", now)
	return m, cx
}

func TestInitialSensorRequest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, surveyed := range []bool{false, true} {
		m, c := fixture(now)
		if !surveyed {
			c.ObserverID = "unsurveyed"
		}
		c.Publication.AggregateUse = identity.AggregatePublicAttributed
		noRequest := func(session string) {
			t.Helper()
			if _, _, r := m.Pending(c, session, now); r != nil {
				t.Fatalf("unexpected sensor request for %q on %q: %x", c.ObserverID, session, r)
			}
		}
		m.BeginSession(c, "no-profile", 2)
		noRequest("no-profile")
		m.RequestInitialSensors(c.ObserverID)
		c.Publication.AggregateUse = identity.AggregatePublicAnonymous
		m.BeginSession(c, "anonymous", 2)
		noRequest("anonymous")
		c.Publication.AggregateUse = identity.AggregatePublicAttributed
		m.BeginSession(c, "current", 2)
		noRequest("anonymous")
		_, _, r := m.Pending(c, "current", now)
		if len(r) != 20 || !bytes.Equal(r[:4], []byte{1, 1, 0, 0}) ||
			binary.BigEndian.Uint64(r[4:]) == 0 || binary.BigEndian.Uint64(r[12:]) != uint64(now.Unix()+30) {
			t.Fatalf("initial environment poll for %q: %x", c.ObserverID, r)
		}
		noRequest("current")
		m.BeginSession(c, "reconnected", 2)
		noRequest("reconnected")
	}
}

func TestInitialSensorRequestYieldsToOperator(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m, c := fixture(now)
	m.RequestInitialSensors(c.ObserverID)
	c.Publication.AggregateUse = identity.AggregatePublicAttributed
	m.BeginSession(c, "current", 2)
	s := m.stations[c.ObserverID]
	s.request, s.scopes, s.expires = 99, 7, now.Unix()+20
	_, _, r := m.Pending(c, "current", now)
	if !bytes.Equal(r, snapshotRequest(99, 7, s.expires)) {
		t.Fatalf("operator request replaced: %x", r)
	}
}

func TestIndependentAlarmAndUnknownRecovery(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m, cx := fixture(now)
	s := reception.Sample{ExpectationID: uint64(now.Unix()), Valid: 1, Expected: [8]uint8{99}, Observed: [8]uint8{99}}
	s.Matched[0] = 3 // two of twelve, even though the edge reports no alarm and false counts
	check := func(second int, valid uint8, id uint64) *reception.Check {
		s.Unix = now.Unix() + int64(second)
		s.UptimeMS = uint64(second+1) * 1000
		s.Valid = valid
		s.ExpectationID = id
		return m.Check(cx, "session", s, now.Add(time.Duration(second)*time.Second))
	}
	for second := 0; second <= 5; second++ {
		check(second, 1, uint64(now.Unix()))
	}
	got := check(6, 1, uint64(now.Unix()))
	if got.Alarm != 1 || got.Disagreement != 1 || got.Expected[0] != 12 || got.Observed[0] != 2 {
		t.Fatalf("independent deficit: %+v", got)
	}
	s.Matched[0] = 255
	s.Matched[1] = 15
	check(7, 1, uint64(now.Unix()))
	check(10, 0, uint64(now.Unix())) // unknown interrupts recovery
	if got = check(13, 1, uint64(now.Unix())); got.Alarm != 1 {
		t.Fatal("unknown cleared alarm")
	}
	check(15, 1, 123) // unknown forecast interrupts recovery too
	for second := 16; second < 21; second++ {
		if check(second, 1, uint64(now.Unix())).Alarm != 1 {
			t.Fatal("recovery dwell ended early")
		}
	}
	if check(21, 1, uint64(now.Unix())).Alarm != 0 {
		t.Fatal("sustained recovery did not clear")
	}
	if m.Check(cx, "other-session", s, now) != nil {
		t.Fatal("accepted another session")
	}
}

func TestRepeatedMeasurementDoesNotAdvanceAlarm(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m, cx := fixture(now)
	s := reception.Sample{ExpectationID: uint64(now.Unix()), Valid: 1, UptimeMS: 1000}
	for second := 0; second < 12; second++ {
		s.Unix = now.Unix() + int64(second)
		if got := m.Check(cx, "session", s, now.Add(time.Duration(second)*time.Second)); got.Alarm != 0 {
			t.Fatal("repeated measurement advanced dwell")
		}
	}
	// A delayed sample cannot finish onset, and neither can a subsequent fresh sample.
	s.UptimeMS = 2000
	s.Unix = now.Unix() + 3
	m.Check(cx, "session", s, now.Add(30*time.Second))
	s.UptimeMS = 31000
	s.Unix = now.Unix() + 30
	if m.Check(cx, "session", s, now.Add(30*time.Second)).Alarm != 0 {
		t.Fatal("stale report bridged onset")
	}
}

func TestSameSecondMeasurementsPreserveAlarmDwell(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m, cx := fixture(now)
	s := reception.Sample{ExpectationID: uint64(now.Unix()), Valid: 1}
	for i, second := range []int64{0, 0, 1, 2, 3, 4, 5} {
		s.Unix = now.Unix() + second
		s.UptimeMS = uint64(i+1) * 1000
		got := m.Check(cx, "session", s, now.Add(time.Duration(second)*time.Second))
		want := uint8(0)
		if second == 5 {
			want = 1
		}
		if got.Alarm != want {
			t.Fatalf("sample %d at second %d: alarm = %d, want %d", i, second, got.Alarm, want)
		}
	}
}

func TestObservePowerRejectsUnknownElevation(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, elevation := range []int16{-1, 91} {
		m, _ := fixture(now)
		before := m.stations["edge"].modelRevision
		m.ObservePower("edge", now, []reception.PowerObservation{{GNSS: 0, SV: 12, Signal: reception.Satellite, CN0: 40, Elevation: elevation}})
		if got := m.stations["edge"].modelRevision; got != before {
			t.Fatalf("elevation %d changed revision from %d to %d", elevation, before, got)
		}
	}
}

func TestPowerForecastAndIndependentRecomputation(t *testing.T) {
	baseUnix := int64(1_800_000_000)
	_, bin := func() (int64, uint16) {
		// Keep both training reports and the forecast midpoint inside one
		// five-minute sidereal cell.
		cycle := baseUnix / reception.SiderealSeconds
		phase := baseUnix % reception.SiderealSeconds
		return cycle, uint16(phase / reception.PowerPhaseSeconds)
	}()
	phase := int64(bin)*reception.PowerPhaseSeconds + 60
	cycle := baseUnix / reception.SiderealSeconds
	at := func(day int) time.Time { return time.Unix((cycle+int64(day))*reception.SiderealSeconds+phase, 0) }
	site := reception.Site{Observer: "edge", Position: []float64{0, 0, 0}, Signals: []string{"0:0"}, Elevation: 20,
		RadiusM: 1000, AlarmSeconds: 5, ClearSeconds: 5, MinExpected: 1, MinMissing: 1, MissingPercent: 100,
		PowerModelEpoch: "antenna-1", PowerMinDeviation: 6, PowerMADMultiplier: 4, PowerMinSupport: 3}
	m := New(reception.Config{Stations: []reception.Site{site}}, func(_ identity.ObserverContext, _ reception.Site, now time.Time) reception.Expectation {
		return reception.Expectation{ID: uint64(now.Unix()), Issued: now.Unix(), RadiusM: 1000, AlarmSeconds: 5, ClearSeconds: 5,
			MinExpected: 1, MinMissing: 1, MissingPercent: 100,
			Entries: []reception.Entry{{GNSS: 0, SV: 12, Signal: reception.Satellite, Slots: 31}}}
	})
	for day, cn0 := range []uint8{40, 42, 41, 41} {
		m.ObservePower("edge", at(day), []reception.PowerObservation{{GNSS: 0, SV: 12, Signal: reception.Satellite, CN0: cn0, Elevation: 40}})
	}
	snapshots, err := m.PowerModels(true)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("model snapshot: %d %v", len(snapshots), err)
	}
	restored := New(reception.Config{Stations: []reception.Site{site}}, func(_ identity.ObserverContext, _ reception.Site, now time.Time) reception.Expectation {
		return reception.Expectation{}
	})
	if id, err := restored.RestorePowerModel("edge", snapshots[0].ModelID, snapshots[0].Data); err != nil || id != snapshots[0].ModelID {
		t.Fatalf("model restore: %d %v", id, err)
	}
	if dirty, err := restored.PowerModels(true); err != nil || len(dirty) != 0 {
		t.Fatalf("restored model is dirty: %d %v", len(dirty), err)
	}
	cx := identity.ObserverContext{ObserverID: "edge"}
	m.BeginSession(cx, "session", 2)
	forecastAt := at(3)
	baseWire, powerWire, _ := m.Pending(cx, "session", forecastAt)
	base, err := reception.Decode(baseWire)
	if err != nil {
		t.Fatal(err)
	}
	power, err := reception.DecodePowerExpectation(powerWire)
	if err != nil {
		t.Fatal(err)
	}
	if power.Entries[0].Valid&1 == 0 || power.Entries[0].Expected[0] != 41 || power.Entries[0].Support[0] != 3 {
		t.Fatalf("mature power reference: %+v", power.Entries[0])
	}
	sample := reception.PowerSample{Count: 1, Flags: reception.PowerFlagLocal | reception.PowerFlagRemote,
		ExpectationID: base.ID, RemoteModelID: power.ModelID, LocalModelID: 123, Unix: base.Issued}
	sample.ObservedValid[0], sample.Observed[0] = 1, 60
	sample.LocalAssessment.Valid[0], sample.LocalAssessment.Bad[0] = 1, 1
	// Claim that the delivered reference found no comparable entry. The
	// collector must reconstruct the opposite result from Observed.
	for second := 0; second <= 6; second++ {
		sample.Unix = base.Issued + int64(second)
		sample.UptimeMS = uint64(second+1) * 1000
		check := m.CheckPower(cx, "session", sample, forecastAt.Add(time.Duration(second)*time.Second))
		if check.RemoteValid != 1 || check.RemoteAbnormal != 1 || check.JointAbnormal != 1 || check.ReportDisagreement != 1 {
			t.Fatalf("power recomputation at %d: %+v", second, check)
		}
		if second == 3 {
			older := sample
			older.UptimeMS--
			older.ExpectationID = 0
			m.CheckPower(cx, "session", older, forecastAt.Add(4*time.Second))
			older = sample
			older.ObservedValid[0] = 0
			m.CheckPower(cx, "session", older, forecastAt.Add(4*time.Second))
		}
		if second == 6 && (check.RemoteAlarm != 1 || check.JointAlarm != 1) {
			t.Fatalf("power dwell did not alarm: %+v", check)
		}
	}

	legacy := New(reception.Config{Stations: []reception.Site{site}}, func(_ identity.ObserverContext, _ reception.Site, now time.Time) reception.Expectation {
		return base
	})
	legacy.BeginSession(cx, "legacy", 1)
	if _, p, _ := legacy.Pending(cx, "legacy", forecastAt); len(p) != 0 {
		t.Fatal("power companion sent to a reception-v1 client")
	}
}

func TestSnapshotControls(t *testing.T) {
	now := time.Now()
	m, cx := fixture(now)
	call := func(method, body, token, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/gnss/api/v2/station-snapshot", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		return w
	}
	q := `{"observer_id":"edge","request_id":"42","scopes":7}`
	if w := call("POST", q, "read-credential", ""); w.Code != 401 {
		t.Fatalf("read credential: %d", w.Code)
	}
	if w := call("POST", q, "control-test", "https://example.invalid"); w.Code != 401 {
		t.Fatalf("browser control: %d", w.Code)
	}
	for _, bad := range []string{strings.Replace(q, `"42"`, `42`, 1), strings.Replace(q, `"42"`, `"042"`, 1), strings.Replace(q, `:7`, `:8`, 1), q + `{}`} {
		if w := call("POST", bad, "control-test", ""); w.Code != 400 {
			t.Fatalf("bad command accepted: %s %d", bad, w.Code)
		}
	}
	for i := 0; i < 2; i++ {
		if w := call("POST", q, "control-test", ""); w.Code != 202 {
			t.Fatalf("idempotent request: %d %s", w.Code, w.Body.String())
		}
	}
	_, _, frame := m.Pending(cx, "session", now.Add(time.Second))
	if len(frame) != 20 || frame[1] != 7 || binary.BigEndian.Uint64(frame[4:]) != 42 {
		t.Fatalf("command frame: %x", frame)
	}
	if _, _, b := m.Pending(cx, "old-session", now); len(b) != 0 {
		t.Fatal("command escaped active session")
	}
	if w := call("POST", strings.Replace(q, `"42"`, `"43"`, 1), "control-test", ""); w.Code != 409 {
		t.Fatal("replaced pending command")
	}
	m.SnapshotResult(cx, "old-session", reception.SnapshotResult{ID: 42, Status: 1, Scopes: 7})
	if m.stations["edge"].result != nil {
		t.Fatal("stale result accepted")
	}
	m.SnapshotResult(cx, "session", reception.SnapshotResult{ID: 42, Status: 2, Scopes: 3})
	if _, _, b := m.Pending(cx, "session", now.Add(2*time.Second)); len(b) != 0 {
		t.Fatal("completed command resent")
	}
	if w := call("POST", strings.Replace(q, `:7`, `:1`, 1), "control-test", ""); w.Code != 409 {
		t.Fatal("reused command ID with new scopes")
	}
	if w := call("POST", strings.Replace(q, `"42"`, `"43"`, 1), "control-test", ""); w.Code != 202 {
		t.Fatal("new request after completion rejected")
	}
	if _, _, b := m.Pending(cx, "session", now.Add(time.Minute)); len(b) != 0 {
		t.Fatal("expired command sent")
	}
}

// A forecast that cannot be encoded is counted and logged, and retried at the
// forecast cadence rather than recomputed on every control poll.
func TestUnencodableForecastIsCountedLoggedAndNotSpunOn(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	digest := sha256.Sum256([]byte("control-test"))
	calls := 0
	m := New(reception.Config{OperatorTokenSHA256: hex.EncodeToString(digest[:]), Stations: []reception.Site{{Observer: "edge"}}},
		func(_ identity.ObserverContext, _ reception.Site, at time.Time) reception.Expectation {
			calls++
			e := reception.Expectation{ID: uint64(at.Unix()), Issued: at.Unix(), RadiusM: 1000, AlarmSeconds: 5, ClearSeconds: 5, MinExpected: 4, MinMissing: 3, MissingPercent: 50}
			// One distinct entry more than the wire format carries.
			for i := 0; i <= reception.MaxEntries; i++ {
				e.Entries = append(e.Entries, reception.Entry{GNSS: uint8(i % 4), SV: uint8(i/4 + 1), Signal: reception.Satellite, Slots: 31})
			}
			return e
		})
	var logged bytes.Buffer
	m.SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))
	cx := identity.ObserverContext{ObserverID: "edge"}
	m.BeginSession(cx, "session", 2)
	before := testutil.ToFloat64(forecastEncodeFailures.WithLabelValues("edge", "reception"))
	forecast, power, _ := m.Pending(cx, "session", now)
	if len(forecast) != 0 || len(power) != 0 {
		t.Fatal("an unencodable forecast was sent")
	}
	if calls != 1 {
		t.Fatalf("forecast computed %d times", calls)
	}
	if got := testutil.ToFloat64(forecastEncodeFailures.WithLabelValues("edge", "reception")); got != before+1 {
		t.Fatalf("encode failures = %v, want %v", got, before+1)
	}
	if !strings.Contains(logged.String(), "could not be encoded") || !strings.Contains(logged.String(), "observer=edge") {
		t.Fatalf("failure not logged:\n%s", logged.String())
	}
	// Control polls inside the cadence do not recompute the forecast.
	for second := 5; second < 30; second += 5 {
		m.Pending(cx, "session", now.Add(time.Duration(second)*time.Second))
	}
	if calls != 1 {
		t.Fatalf("forecast recomputed %d times inside one cadence", calls)
	}
	// At the cadence it is retried and counted again; the log stays bounded.
	m.Pending(cx, "session", now.Add(forecastEvery))
	if calls != 2 {
		t.Fatalf("forecast not retried at the cadence: %d calls", calls)
	}
	if got := testutil.ToFloat64(forecastEncodeFailures.WithLabelValues("edge", "reception")); got != before+2 {
		t.Fatalf("encode failures = %v, want %v", got, before+2)
	}
	if lines := strings.Count(logged.String(), "could not be encoded"); lines != 1 {
		t.Fatalf("%d log lines inside %v, want one", lines, forecastWarnEvery)
	}
}

// A refused control credential is counted; an accepted one is not.
func TestRefusedControlCredentialIsCounted(t *testing.T) {
	now := time.Now()
	m, _ := fixture(now)
	call := func(token string) int {
		r := httptest.NewRequest("GET", "/gnss/api/v2/station-snapshot?observer_id=edge", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		return w.Code
	}
	before := testutil.ToFloat64(controlauth.FailuresTotal.WithLabelValues("station-snapshot"))
	if code := call("read-credential"); code != 401 {
		t.Fatalf("wrong credential: %d", code)
	}
	if got := testutil.ToFloat64(controlauth.FailuresTotal.WithLabelValues("station-snapshot")); got != before+1 {
		t.Fatalf("failures after a wrong credential = %v, want %v", got, before+1)
	}
	if code := call("control-test"); code != 200 {
		t.Fatalf("right credential: %d", code)
	}
	if got := testutil.ToFloat64(controlauth.FailuresTotal.WithLabelValues("station-snapshot")); got != before+1 {
		t.Fatalf("an accepted credential moved the failure counter: %v", got)
	}
}

func TestOrderedCoverageDwell(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, alarm := range []uint8{0, 1} {
		for _, gap := range []string{"none", "invalid", "expired"} {
			m, c := fixture(now)
			st := m.stations["edge"]
			st.machine.Alarm = alarm
			check := func(up uint64, sec int, valid uint8, id uint64) uint8 {
				sample := reception.Sample{ExpectationID: id, Unix: now.Unix() + int64(sec), UptimeMS: up, Valid: valid}
				if alarm == 1 {
					sample.Matched[0] = 255
					sample.Matched[1] = 15
				}
				return m.Check(c, "session", sample, now.Add(time.Duration(sec)*time.Second)).Alarm
			}
			id := uint64(now.Unix())
			check(10, 0, 1, id)
			check(9, 1, 1, 0)
			check(8, 2, 0, id)
			check(10, 3, 0, id)
			if gap == "invalid" {
				check(12, 4, 0, id)
				check(11, 4, 1, id)
				if st.availability.uptime != 12 {
					t.Fatal("invalid measurement lost watermark")
				}
			}
			if gap == "expired" {
				check(10, 16, 1, id)
			}
			want := alarm
			if gap == "none" {
				want ^= 1
			}
			sec := 5
			if gap == "expired" {
				sec = 17
			}
			if got := check(13, sec, 1, id); got != want {
				t.Fatalf("gap %s alarm %d got %d", gap, alarm, got)
			}
		}
	}
}

func TestSnapshotScopeAndDeadline(t *testing.T) {
	start := time.Unix(1800000000, 0)
	m, c := fixture(start)
	st := m.stations["edge"]
	st.request = 42
	st.expires = start.Unix() + 30
	for requested := uint8(1); requested <= 7; requested++ {
		st.scopes = requested
		for completed := uint8(0); completed <= 7; completed++ {
			for status := uint8(1); status <= 4; status++ {
				st.result = nil
				r := reception.SnapshotResult{ID: 42, Status: status, Scopes: completed}
				m.snapshotResultAt(c, "session", r, start.Add(30*time.Second))
				if st.result != nil {
					t.Fatal("deadline was inclusive")
				}
				m.snapshotResultAt(c, "session", r, start.Add(30*time.Second-time.Nanosecond))
				want := status == 1 && completed == requested || status == 2 && completed&^requested == 0 && completed != requested || status >= 3 && completed == 0
				if (st.result != nil) != want {
					t.Fatalf("request %d result %+v", requested, r)
				}
			}
		}
	}
	st.result = nil
	done := reception.SnapshotResult{ID: 42, Status: 1, Scopes: 7}
	m.snapshotResultAt(c, "session", done, start)
	m.snapshotResultAt(c, "session", done, start.Add(time.Minute))
	m.snapshotResultAt(c, "session", reception.SnapshotResult{ID: 42, Status: 2, Scopes: 3}, start.Add(time.Second))
	if *st.result != done {
		t.Fatal("terminal result changed")
	}
	m.BeginSession(c, "next", 2)
	if !st.lastControl.IsZero() {
		t.Fatal("session inherited readiness")
	}
	m.Pending(c, "next", start.Add(time.Minute))
	if st.lastControl.IsZero() {
		t.Fatal("control poll did not establish readiness")
	}
}
