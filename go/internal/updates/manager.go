// Package updates retains operator requests and device-reported transitions.
// It cannot authorize firmware: every device verifies its own signed repository.
package updates

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ptudor/navlistener/internal/controlauth"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/wire"
)

type Device struct {
	Observer     string `toml:"observer_id" json:"observer_id"`
	Enrollment   string `toml:"enrollment_id" json:"enrollment_id"`
	Organization string `toml:"organization_id" json:"organization_id"`
	Collector    string `toml:"collector_instance_id" json:"collector_instance_id"`
}

func (d Device) key() string { b, _ := json.Marshal(d); return string(b) }
func device(c identity.ObserverContext) Device {
	return Device{c.ObserverID, c.EnrollmentID, c.OrganizationID, c.CollectorInstanceID}
}

type Principal struct {
	ReceiverFirmware bool     `toml:"receiver_firmware"`
	ID               string   `toml:"id"`
	TokenSHA256      string   `toml:"token_sha256"`
	Devices          []Device `toml:"device"`
}

// A single published repository supplies rollout decisions for all field devices.
type Config struct {
	ArchiveRetired bool        `toml:"archive_retired"`
	StateFile      string      `toml:"state_file"`
	Repository     string      `toml:"repository_path"`
	Principals     []Principal `toml:"principal"`
}
type Transition struct {
	At     time.Time         `json:"at"`
	Status wire.UpdateStatus `json:"status"`
	// HardwareTrust is what the collector verified for the session that made
	// this report. It sits beside the status rather than inside it because the
	// status is the device's own account and this is not.
	HardwareTrust string `json:"hardware_trust,omitempty"`
}
type RequestAudit struct {
	ID      string             `json:"request_id"`
	Actor   string             `json:"actor"`
	Created time.Time          `json:"created"`
	Command wire.UpdateCommand `json:"command"`
}
type Record struct {
	Device    Device             `json:"device"`
	Command   wire.UpdateCommand `json:"command"`
	RequestID string             `json:"request_id"`
	Actor     string             `json:"actor"`
	Created   time.Time          `json:"created"`
	Status    *wire.UpdateStatus `json:"status,omitempty"`
	// HardwareTrust is the collector-verified hardware trust of the session that
	// made the latest report (none, open, test, trusted). Status.Profile beside
	// it is the device's own label; only this value is evidence. Empty until a
	// report has been received.
	HardwareTrust string         `json:"hardware_trust,omitempty"`
	Received      time.Time      `json:"received"`
	Session       string         `json:"session"`
	Sequence      uint64         `json:"sequence,string"`
	Transitions   []Transition   `json:"transitions"`
	Requests      []RequestAudit `json:"requests"`
}

// State capacity. The state is one JSON file rewritten whole on every
// transition, so a bounded fleet and bounded per-device history keep each
// commit bounded; Config.Validate refuses a configuration that grants more
// distinct devices than the state can hold, so the session and record caps
// are never reached by a validated deployment.
const (
	maxDevices = 1024 // distinct enrolled devices: records and active sessions
	maxHistory = 32   // transitions and request audits retained per device
	// Reserve independently for the escaped device key and current state
	// (including a cancel), wire statuses, and requests with a 253-byte
	// principal. The opaque observer can expand sixfold in each identity.
	currentBudget    = 12 << 10
	transitionBudget = maxHistory * 1024
	requestBudget    = maxHistory * 768
	maxStateBytes    = 2 + maxDevices*(currentBudget+transitionBudget+requestBudget)
)

type Manager struct {
	// mu guards records, active, fault and verifiesHardware. It is held only
	// to read and to publish, never across the marshal, write and fsync of a
	// commit, so Pending and BeginSession on every push connection are not
	// stalled by storage latency.
	mu sync.Mutex
	// commitMu serialises writers (Report's transition path and request): each
	// one snapshots the state the previous one published, writes it durably,
	// then publishes under mu.
	commitMu      sync.Mutex
	config        Config
	records       map[string]Record
	active        map[string]string
	owners        map[string]uint64
	nextOwner     uint64
	dispatchLocks sync.Map // one mutex per granted device, never held for disk I/O
	lock          *os.File
	fault         error
	now           func() time.Time
	log           *slog.Logger
	// verifiesHardware is set when the push endpoint pins manufacturer keys, so
	// an unverified session is a finding rather than the only possible result.
	verifiesHardware bool
	// writeHook, when set, runs after a commit's snapshot is taken and before
	// its file is written — outside mu. Tests use it to hold a commit open.
	writeHook func()
	// auth records refused control credentials: the endpoint shares the read
	// listener, so a guessed token must leave a trace.
	auth controlauth.Limiter
}

// SetLogger directs the manager's own log lines (capacity refusals) to log.
// Call before the push endpoint serves; the default logger is used otherwise.
func (m *Manager) SetLogger(log *slog.Logger) {
	if m == nil || log == nil {
		return
	}
	m.mu.Lock()
	m.log = log
	m.mu.Unlock()
}

// SetHardwareVerification tells the manager whether the push endpoint verifies
// hardware evidence. Call before the push endpoint serves.
func (m *Manager) SetHardwareVerification(enabled bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.verifiesHardware = enabled
	m.mu.Unlock()
}

func (c Config) Validate() error {
	if c.StateFile == "" {
		if len(c.Principals) > 0 || c.Repository != "" || c.ArchiveRetired {
			return errors.New("update controls require an explicit durable state_file")
		}
		return nil
	}
	if !filepath.IsAbs(c.StateFile) || !filepath.IsAbs(c.Repository) || len(c.Principals) == 0 || len(c.Principals) > 128 {
		return errors.New("update controls require absolute state/repository paths and bounded explicit principals")
	}
	ids, tokens := map[string]bool{}, map[[sha256.Size]byte]bool{}
	devices := map[string]bool{}
	for _, p := range c.Principals {
		token, err := hex.DecodeString(p.TokenSHA256)
		if !identity.ValidScopeID(p.ID) || ids[p.ID] || err != nil || len(token) != sha256.Size || tokens[[sha256.Size]byte(token)] || len(p.Devices) == 0 || len(p.Devices) > 128 {
			return errors.New("invalid update principal")
		}
		ids[p.ID] = true
		tokens[[sha256.Size]byte(token)] = true
		seen := map[string]bool{}
		for _, d := range p.Devices {
			if !identity.ValidOpaqueObserverID(d.Observer) || len(d.Observer) > 256 || !identity.ValidScopeID(d.Enrollment) || !identity.ValidScopeID(d.Organization) || !identity.ValidScopeID(d.Collector) || seen[d.Observer] {
				return errors.New("invalid or ambiguous update device grant")
			}
			seen[d.Observer] = true
			devices[d.key()] = true
		}
	}
	// Several principals may be granted one device; the state holds one record
	// and one session per device, so the fleet is counted by distinct device.
	// Beyond the capacity a device would be enrolled but never get a session,
	// a record or a command — silently — so the configuration is refused.
	if len(devices) > maxDevices {
		return fmt.Errorf("update principals grant %d distinct devices; the update state holds at most %d", len(devices), maxDevices)
	}
	return nil
}
func Open(c Config) (*Manager, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.StateFile == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(c.StateFile), 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(c.StateFile+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	m := &Manager{config: c, records: map[string]Record{}, active: map[string]string{}, owners: map[string]uint64{}, lock: lock, now: time.Now, log: slog.Default()}
	records, err := c.enrollments(true)
	if err != nil {
		m.Close()
		return nil, err
	}
	m.records = records
	return m, nil
}

// Preflight checks an existing state file exactly as Open would load it, and
// nothing else: it does not create the state directory or the lock file and
// never takes the instance lock, which the running daemon legitimately holds
// while a configuration check runs beside it. The directory's writability is
// the configuration loader's check.
func (c Config) Preflight() error {
	if c.StateFile == "" {
		return nil
	}
	_, err := c.enrollments(false)
	return err
}

// loadRecords reads the state file, or returns an empty map when it does not
// exist yet. It is the one reader shared by Open and Preflight, so a file the
// daemon would refuse is refused by the configuration check too.
func loadRecords(path string) (map[string]Record, error) {
	records := map[string]Record{}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return records, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("update state must be a regular file")
	}
	if info.Size() > maxStateBytes || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("update state must be private and bounded")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	if records == nil {
		return nil, errors.New("invalid update state: expected an object, found null")
	}
	if len(records) > maxDevices {
		return nil, errors.New("update state device limit exceeded")
	}
	for key, r := range records {
		if key != r.Device.key() || !r.validStored() {
			return nil, errors.New("invalid persisted update record")
		}
	}
	return records, nil
}

func validAudit(a RequestAudit) bool {
	return len(a.ID) == 32 && strings.Trim(a.ID, "0123456789abcdef") == "" && identity.ValidScopeID(a.Actor) &&
		!a.Created.IsZero() && a.Command.Valid() && a.Created.Unix() < int64(a.Command.Expires)
}

func validTrust(value string) bool {
	switch identity.HardwareTrust(value) {
	case "", identity.HardwareTrustNone, identity.HardwareTrustOpen, identity.HardwareTrustTest, identity.HardwareTrustTrusted:
		return true
	}
	return false
}

func (r Record) validStored() bool {
	d := r.Device
	if !identity.ValidOpaqueObserverID(d.Observer) || len(d.Observer) > 256 || !identity.ValidScopeID(d.Organization) || !identity.ValidScopeID(d.Enrollment) || !identity.ValidScopeID(d.Collector) ||
		len(r.Transitions) > maxHistory || len(r.Requests) > maxHistory || !validTrust(r.HardwareTrust) {
		return false
	}
	if r.Status != nil {
		if !r.Status.ValidStored() || !wire.ValidSession(r.Session) || r.Received.IsZero() {
			return false
		}
	} else if r.Session != "" || r.Sequence != 0 || !r.Received.IsZero() || len(r.Transitions) != 0 || r.HardwareTrust != "" || r.Command.ID != 0 {
		return false
	}
	for _, tr := range r.Transitions {
		if tr.At.IsZero() || !tr.Status.ValidStored() || !validTrust(tr.HardwareTrust) {
			return false
		}
	}
	current := RequestAudit{r.RequestID, r.Actor, r.Created, r.Command}
	if r.Command.ID == 0 {
		return current == (RequestAudit{}) && len(r.Requests) == 0
	}
	if !validAudit(current) {
		return false
	}
	seen := make(map[string]bool, len(r.Requests))
	var last uint64
	for _, a := range r.Requests {
		if !validAudit(a) || seen[a.ID] || a.Command.ID <= last || a.Command.ID > r.Command.ID {
			return false
		}
		seen[a.ID] = true
		last = a.Command.ID
	}
	return len(r.Requests) == 0 || r.Requests[len(r.Requests)-1] == current
}

func (m *Manager) Close() error {
	if m == nil || m.lock == nil {
		return nil
	}
	return m.lock.Close()
}

// snapshotLocked returns the state to serialise for a commit of record under
// key: a copy of every current record plus this one. Called with mu held by a
// writer that holds commitMu, so the copy is the state the previous commit
// published and nothing else can add a key before this one is published.
func (m *Manager) snapshotLocked(key string, record Record) (map[string]Record, error) {
	if m.fault != nil {
		return nil, m.fault
	}
	if _, ok := m.records[key]; !ok && len(m.records) >= maxDevices {
		capacityRefusals.WithLabelValues("records").Inc()
		m.log.Warn("update state capacity reached; device record not stored", "observer", record.Device.Observer, "capacity", maxDevices)
		return nil, errors.New("update state capacity reached")
	}
	candidate := make(map[string]Record, len(m.records)+1)
	for k, v := range m.records {
		candidate[k] = v
	}
	candidate[key] = record
	return candidate, nil
}

var errStateCapacity = errors.New("update state exceeds its reserved device or audit capacity")

// writeRecords retains the JSON schema and streams one compact record at a
// time. History cannot borrow from a different device or the current command.
func writeRecords(w io.Writer, records map[string]Record) error {
	if len(records) > maxDevices {
		return errStateCapacity
	}
	keys := make([]string, 0, len(records))
	for key := range records {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := bufio.NewWriter(w)
	out.WriteByte('{')
	for i, key := range keys {
		r := records[key]
		transitions, err := json.Marshal(r.Transitions)
		if err != nil {
			return err
		}
		requests, err := json.Marshal(r.Requests)
		if err != nil {
			return err
		}
		if len(transitions) > transitionBudget || len(requests) > requestBudget {
			return errStateCapacity
		}
		value, err := json.Marshal(struct {
			Record
			Transitions json.RawMessage `json:"transitions"`
			Requests    json.RawMessage `json:"requests"`
		}{r, transitions, requests})
		if err != nil {
			return err
		}
		id, err := json.Marshal(key)
		if err != nil {
			return err
		}
		if len(id)+2+len(value)-len(transitions)-len(requests) > currentBudget {
			return errStateCapacity
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(id)
		out.WriteByte(':')
		if _, err := out.Write(value); err != nil {
			return err
		}
	}
	out.WriteByte('}')
	return out.Flush()
}

// commit writes candidate durably (private temporary file, fsync, rename,
// directory fsync) and then publishes record under key. It runs with commitMu
// held and mu released: the marshal, the write and the fsyncs are the slow
// part, and nothing that only reads the state needs to wait for them. A
// rename whose durability is uncertain faults the manager closed, as before.
func (m *Manager) commit(key string, record Record, candidate map[string]Record) error {
	if m.writeHook != nil {
		m.writeHook()
	}
	replaced, err := saveState(m.config.StateFile, candidate)
	if errors.Is(err, errStateCapacity) {
		capacityRefusals.WithLabelValues("bytes").Inc()
		m.log.Warn("update state capacity exceeded", "observer", record.Device.Observer, "limit", maxStateBytes)
	}
	if err != nil && !replaced {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.fault = fmt.Errorf("update state commit is uncertain; restart after repairing storage: %w", err)
		return m.fault
	}
	// Publish in place rather than swapping in the snapshot: an unchanged
	// report of another device may have refreshed its record under mu while
	// this write was in flight, and that refresh must survive.
	m.records[key] = record
	return nil
}

// saveState reports whether the rename happened, including when the
// directory sync fails after the new file becomes visible.
func saveState(path string, candidate map[string]Record) (bool, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".updates-")
	if err != nil {
		return false, err
	}
	name := f.Name()
	defer os.Remove(name)
	err = writeRecords(f, candidate)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	if err = os.Rename(name, path); err != nil {
		return false, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err == nil {
		err = dir.Sync()
		dir.Close()
	}
	return true, err
}

func (m *Manager) authorized(token, observer string) (string, Device, bool) {
	if len(token) < 32 || len(token) > 512 {
		return "", Device{}, false
	}
	digest := sha256.Sum256([]byte(token))
	for _, p := range m.config.Principals {
		expected, _ := hex.DecodeString(p.TokenSHA256)
		if subtle.ConstantTimeCompare(digest[:], expected) != 1 {
			continue
		}
		for _, d := range p.Devices {
			if d.Observer == observer {
				return p.ID, d, true
			}
		}
	}
	return "", Device{}, false
}

// An observer update grant alone must never enable receiver maintenance.
// Check again on delivery in case an operator revoked a pending grant.
func (m *Manager) receiverAllowed(actor string, d Device) bool {
	for _, p := range m.config.Principals {
		if p.ID == actor && p.ReceiverFirmware {
			for _, granted := range p.Devices {
				if granted == d {
					return true
				}
			}
		}
	}
	return false
}

func (m *Manager) enabled(d Device) bool {
	for _, p := range m.config.Principals {
		for _, allowed := range p.Devices {
			if allowed == d {
				return true
			}
		}
	}
	return false
}

// Serialize the final socket handoff with changes of ownership for this
// device alone. Callers check the finite grant set before allocating a lock.
func (m *Manager) lockDispatch(d Device) func() {
	value, _ := m.dispatchLocks.LoadOrStore(d.key(), &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

// BeginSession pins reports to the most recently admitted authenticated session.
// An older connection cannot overwrite the new boot's status after reconnect.
func (m *Manager) BeginSession(context identity.ObserverContext, session string) uint64 {
	if m == nil {
		return 0
	}
	d := device(context)
	if !m.enabled(d) {
		return 0
	}
	unlock := m.lockDispatch(d)
	defer unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.active) >= maxDevices && m.active[d.key()] == "" {
		// Unreachable for a validated configuration (Validate bounds the
		// distinct devices), but never silent: a device refused here reports
		// into nothing and can never be commanded.
		capacityRefusals.WithLabelValues("sessions").Inc()
		m.log.Warn("update session capacity reached; device reports will be ignored", "observer", d.Observer, "capacity", maxDevices)
		return 0
	}
	m.nextOwner++
	m.active[d.key()] = session
	m.owners[d.key()] = m.nextOwner
	return m.nextOwner
}

// EndSession leaves control disabled until the next authenticated handshake.
// Raw ingestion on other connections continues unchanged.
func (m *Manager) EndSession(ctx identity.ObserverContext, owner uint64) {
	if m == nil || owner == 0 {
		return
	}
	d := device(ctx)
	if !m.enabled(d) {
		return
	}
	unlock := m.lockDispatch(d)
	defer unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owners[d.key()] == owner {
		delete(m.owners, d.key())
		delete(m.active, d.key())
	}
}

func (m *Manager) Dispatch(ctx identity.ObserverContext, owner uint64, send func([]byte) error) error {
	if m == nil || owner == 0 || !m.enabled(device(ctx)) {
		return nil
	}
	unlock := m.lockDispatch(device(ctx))
	defer unlock()
	if cmd := m.Pending(ctx, owner); len(cmd) > 0 {
		return send(cmd)
	}
	return nil
}

// An earlier receipt remains in the audit trail when ownership moves on.
func commandState(r Record, current, now uint64) string {
	id := r.Command.ID
	switch {
	case id == 0:
		return "none"
	case id < current || (r.Status != nil && r.Status.LastCommand > id):
		return "superseded"
	case r.Status != nil && r.Status.LastCommand == id:
		return "accepted"
	case r.Command.Expires <= now:
		return "expired"
	default:
		return "requested"
	}
}

func (m *Manager) Pending(context identity.ObserverContext, owner uint64) []byte {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := device(context)
	r, ok := m.records[d.key()]
	if owner == 0 || m.owners[d.key()] != owner || m.fault != nil || !ok || !m.enabled(d) || commandState(r, r.Command.ID, uint64(m.now().Unix())) != "requested" {
		return nil
	}
	if r.Command.Action >= wire.StageMosaic110 && !m.receiverAllowed(r.Actor, d) {
		return nil
	}
	bytes, _ := r.Command.Encode()
	return bytes
}

// Report is called only for current authenticated receipts, with collector
// receive time and per-session sequence ordering. Replayed samples cannot turn
// an old Requested state into a false Completed state.
func (m *Manager) Report(context identity.ObserverContext, owner uint64, session string, sequence uint64, status wire.UpdateStatus) error {
	if m == nil {
		return nil
	}
	// Writers are serialised by commitMu; mu covers only the read and the
	// publish (see Manager).
	m.commitMu.Lock()
	defer m.commitMu.Unlock()
	m.mu.Lock()
	d := device(context)
	if owner == 0 || m.owners[d.key()] != owner || !m.enabled(d) || m.active[d.key()] != session || session == "" {
		m.mu.Unlock()
		return nil
	}
	r := m.records[d.key()]
	if r.Session == session && sequence <= r.Sequence {
		m.mu.Unlock()
		return nil
	}
	previous := r.Status
	trust := string(context.HardwareTrust)
	if trust == "" {
		trust = string(identity.HardwareTrustNone)
	}
	evidence := verified{trust: trust, oldTrust: r.HardwareTrust, verifies: m.verifiesHardware}
	r.Device = d
	r.Session = session
	r.Sequence = sequence
	r.Received = m.now()
	r.Status = &status
	r.HardwareTrust = trust
	// A reconnect whose evidence verifies differently is a transition even when
	// the device's own report is unchanged: it is the one change a device
	// cannot describe about itself. The raw error code, partition layout and
	// the two key ids are compared as the device sent them: two codes the
	// collector cannot name are still two different errors, and a changed boot
	// or release key id is exactly the evidence wanted when a rotation goes
	// wrong. Progress counters and check times churn and are left out.
	changed := previous == nil || previous.Mode != status.Mode || previous.Channel != status.Channel || previous.State != status.State ||
		previous.Running != status.Running || previous.Available != status.Available || previous.Staged != status.Staged || previous.Failed != status.Failed ||
		previous.Security != status.Security || previous.Profile != status.Profile || previous.Layout != status.Layout ||
		previous.ErrorDomain != status.ErrorDomain || previous.ErrorReason != status.ErrorReason || previous.Error != status.Error ||
		previous.LastCommand != status.LastCommand || previous.BootKey != status.BootKey || previous.ReleaseKey != status.ReleaseKey ||
		evidence.oldTrust != trust
	if !changed {
		m.records[d.key()] = r
		m.mu.Unlock()
		observe(d.Observer, previous, status, evidence, m.now())
		return nil
	}
	r.Transitions = append(append([]Transition(nil), r.Transitions...), Transition{At: m.now(), Status: status, HardwareTrust: trust})
	if len(r.Transitions) > maxHistory {
		r.Transitions = r.Transitions[len(r.Transitions)-maxHistory:]
	}
	candidate, err := m.snapshotLocked(d.key(), r)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.commit(d.key(), r, candidate); err != nil {
		return err
	}
	observe(d.Observer, previous, status, evidence, m.now())
	return nil
}
func (m *Manager) request(actor string, d Device, id string, command wire.UpdateCommand) (Record, error) {
	if command.Action >= wire.StageMosaic110 && !m.receiverAllowed(actor, d) {
		return Record{}, errors.New("receiver firmware grant required")
	}
	m.commitMu.Lock()
	defer m.commitMu.Unlock()
	m.mu.Lock()
	r := m.records[d.key()]
	for _, previous := range r.Requests {
		if previous.ID != id {
			continue
		}
		m.mu.Unlock()
		if previous.Actor != actor || previous.Command.Action != command.Action || previous.Command.Hint != command.Hint || previous.Command.Generation != command.Generation || previous.Command.Release != command.Release {
			return Record{}, errors.New("request_id already has different arguments")
		}
		r.Command = previous.Command
		r.RequestID = previous.ID
		r.Actor = previous.Actor
		r.Created = previous.Created
		return r, nil
	}
	if r.RequestID == id && r.Command.ID != 0 {
		m.mu.Unlock()
		if r.Actor != actor || r.Command.Action != command.Action || r.Command.Hint != command.Hint || r.Command.Generation != command.Generation || r.Command.Release != command.Release {
			return Record{}, errors.New("request_id already has different arguments")
		}
		return r, nil
	}
	if r.Status == nil {
		m.mu.Unlock()
		return Record{}, errors.New("wait for authenticated updater telemetry from this enrolled device")
	}
	if commandState(r, r.Command.ID, uint64(m.now().Unix())) == "requested" && command.Action != 4 {
		m.mu.Unlock()
		return Record{}, errors.New("a request is still pending; inspect it or cancel")
	}
	floor := max(r.Command.ID, r.Status.LastCommand)
	if command.Action >= wire.StageMosaic110 && (r.Status.Running != command.Release || r.Status.Layout != 3 || r.Status.Staged != 0) {
		m.mu.Unlock()
		return Record{}, errors.New("receiver update needs the specified running observer release on layout 3 with no pending observer install")
	}
	if floor == math.MaxUint64 {
		m.mu.Unlock()
		return Record{}, errors.New("command number exhausted")
	}
	command.ID = max(floor+1, uint64(m.now().UnixNano()))
	command.Expires = uint64(m.now().Add(time.Hour).Unix())
	if !command.Valid() {
		m.mu.Unlock()
		return Record{}, errors.New("invalid update request")
	}
	r.Device = d
	r.Command = command
	r.RequestID = id
	r.Actor = actor
	r.Created = m.now()
	r.Requests = append(append([]RequestAudit(nil), r.Requests...), RequestAudit{id, actor, r.Created, command})
	if len(r.Requests) > maxHistory {
		r.Requests = r.Requests[len(r.Requests)-maxHistory:]
	}
	candidate, err := m.snapshotLocked(d.key(), r)
	m.mu.Unlock()
	if err != nil {
		return Record{}, err
	}
	if err := m.commit(d.key(), r, candidate); err != nil {
		return Record{}, err
	}
	return r, nil
}
