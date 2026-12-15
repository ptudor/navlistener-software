package commissioning

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"github.com/ptudor/navlistener/internal/identity"
)

// Rejection reasons are stable strings: they label metrics and appear in logs.
const (
	// ReasonUnconfigured is reported by a collector that pins no manufacturer
	// keys: it reads evidence to keep the handshake in step and proves nothing.
	ReasonUnconfigured = "unconfigured"
	ReasonMalformed    = "malformed"
	ReasonSignature    = "signature"
	ReasonProduct      = "product"
	ReasonIdentity     = "identity"
	ReasonUnlisted     = "unlisted"
	ReasonRevoked      = "revoked"
	ReasonSuperseded   = "superseded"
	ReasonProofMissing = "proof_missing"
	ReasonProof        = "proof"
)

// Rejection explains why presented evidence established no hardware trust.
// A rejection never ends a session by itself: evidence labels data, and the
// operational credential decides admission.
type Rejection struct {
	Reason string
	Err    error
}

func (r *Rejection) Error() string {
	return "commissioning evidence rejected (" + r.Reason + "): " + r.Err.Error()
}
func (r *Rejection) Unwrap() error { return r.Err }

func reject(reason string, err error) (Result, error) {
	return Result{Trust: identity.HardwareTrustNone}, &Rejection{Reason: reason, Err: err}
}

// Result is what verified evidence established for one session.
type Result struct {
	ManufacturerAuthorityID string
	CommissioningSignerSPKI string
	RegistrySignerSPKI      string
	Trust                   identity.HardwareTrust
	Statement               Statement
	Fingerprint             [32]byte
}

// Verifier evaluates device evidence against the pinned manufacturer keys and,
// when configured, the current signed registry.
type Verifier struct {
	manufacturerAuthorityID string
	manufacturer            *KeySet
	products                []ProductPolicy
	registryKeys            *KeySet
	requireEntry            bool
	registry                atomic.Pointer[RegistryIndex]
	// floor is the newest registry sequence adopted by an earlier process, read
	// from statePath. Nothing older is ever loaded, even as the first registry.
	floor        atomic.Uint64
	statePath    string
	stateParent  os.FileInfo
	initialState registryState
	stateDirty   atomic.Bool
	recorded     uint64 // last sequence written to statePath; owned by WatchRegistry
}

// NewVerifier pins the manufacturer keys. Without a registry every valid
// record is honoured and nothing can be withdrawn.
func NewVerifier(manufacturerAuthorityID string, manufacturer *KeySet) (*Verifier, error) {
	if !identity.ValidScopeID(manufacturerAuthorityID) {
		return nil, errors.New("manufacturer authority id is required and must be a valid scope id")
	}
	if manufacturer == nil {
		return nil, errors.New("manufacturer keys are required")
	}
	return &Verifier{manufacturerAuthorityID: manufacturerAuthorityID, manufacturer: manufacturer}, nil
}

// UseRegistry pins the registry keys. requireEntry additionally withholds
// trust from a board the loaded registry does not list; leave it false where a
// registry copy may lag behind newly commissioned boards.
func (v *Verifier) UseRegistry(keys *KeySet, requireEntry bool) error {
	if keys == nil {
		return errors.New("registry keys are required")
	}
	v.registryKeys, v.requireEntry = keys, requireEntry
	return nil
}

// SetRegistryFloor refuses any registry older than sequence, including the first
// one loaded. It only ever rises. A configuration check uses it with
// ReadRegistryState to predict what the daemon will accept without writing.
func (v *Verifier) SetRegistryFloor(sequence uint64) {
	for {
		current := v.floor.Load()
		if sequence <= current || v.floor.CompareAndSwap(current, sequence) {
			return
		}
	}
}

// UseRegistryState makes the registry sequence survive a restart: the recorded
// sequence becomes the floor now, and WatchRegistry records each registry it
// adopts. Call before WatchRegistry.
func (v *Verifier) UseRegistryState(path string) error {
	if path == "" {
		return errors.New("registry state path is required")
	}
	d, err := openStateDirectory(path, nil)
	if err != nil {
		return err
	}
	defer d.Close()
	floor, err := d.read(path, v.manufacturerAuthorityID)
	if err != nil {
		return err
	}
	v.SetRegistryFloor(floor.RegistrySequence)
	v.statePath, v.initialState, v.stateParent = path, floor, d.info
	// A legacy sequence remains binding. The first verified registry at
	// or above it must also persist the digest before startup succeeds.
	if floor.Digest != "" {
		v.recorded = floor.RegistrySequence
	}
	return nil
}

// LoadRegistry verifies and adopts a registry. A registry older than the one
// already loaded, or than the recorded floor, is refused, so a stale copy
// cannot restore a withdrawn board.
func (v *Verifier) LoadRegistry(data []byte) (*RegistryIndex, error) {
	if v.registryKeys == nil {
		return nil, errors.New("no registry keys are pinned")
	}
	ix, err := VerifyRegistry(data, v.registryKeys, v.manufacturerAuthorityID)
	if err != nil {
		return nil, err
	}
	if floor := v.floor.Load(); ix.Sequence < floor {
		return nil, fmt.Errorf("registry sequence %d is older than sequence %d, which this collector has already adopted", ix.Sequence, floor)
	}
	for {
		current := v.registry.Load()
		if current != nil && ix.Sequence < current.Sequence {
			return nil, fmt.Errorf("registry sequence %d is older than the loaded sequence %d", ix.Sequence, current.Sequence)
		}
		if (current != nil && current.Sequence == ix.Sequence && current.signedDigest != ix.signedDigest) ||
			(v.initialState.RegistrySequence == ix.Sequence && v.initialState.Digest != "" && v.initialState.Digest != ix.signedDigest) {
			return nil, fmt.Errorf("conflicting signed registry content at sequence %d", ix.Sequence)
		}
		if v.registry.CompareAndSwap(current, ix) {
			return ix, nil
		}
	}
}

// Registry returns the loaded registry, or nil.
func (v *Verifier) Registry() *RegistryIndex { return v.registry.Load() }

// WatchRegistry loads path and reloads it whenever the file changes, until ctx
// ends. The first load is synchronous and its failure is returned, so a
// collector configured with a registry never starts without one. A later
// reload that fails keeps the registry already in force and is logged.
//
// With UseRegistryState, each adopted sequence is recorded. At startup a state
// file that cannot be written is a failure like any other. On a later reload
// the registry is adopted regardless — it may carry a withdrawal, and refusing
// it to protect the floor would leave that withdrawal unapplied — and the
// failure is logged and passed to loaded, so it is not silent.
func (v *Verifier) WatchRegistry(ctx context.Context, path string, every time.Duration, log *slog.Logger, loaded func(*RegistryIndex, error)) error {
	if every <= 0 {
		return errors.New("registry reload interval must be positive")
	}
	if log == nil {
		log = slog.Default()
	}
	seen, err := v.loadRegistryFile(path)
	if err == nil {
		err = v.recordRegistrySequence()
	}
	if loaded != nil {
		loaded(v.Registry(), err)
	}
	if err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		var retryAt time.Time
		backoff := every
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			next, data, err := readRegistryFile(path)
			adopted := false
			if !next.same(seen) {
				seen = next
				if err == nil {
					err = v.adoptRegistry(path, data)
				}
				if err != nil {
					if loaded != nil {
						loaded(v.Registry(), err)
					}
					log.Error("registry reload failed, keeping the registry in force", "path", path, "error", err)
				} else {
					adopted = true
					log.Info("registry reloaded", "path", path, "sequence", v.Registry().Sequence, "boards", v.Registry().Len())
				}
			}
			// Persist the latest adopted withdrawal independently of the file
			// stamp, including while a later registry is missing or invalid.
			if !adopted && (!v.stateDirty.Load() || time.Now().Before(retryAt)) {
				continue
			}
			err = v.recordRegistrySequence()
			if err != nil {
				log.Error("registry sequence not durable, will retry", "path", v.statePath, "error", err)
				retryAt = time.Now().Add(backoff)
				backoff = min(2*backoff, time.Minute)
			} else {
				backoff = every
			}
			if loaded != nil {
				loaded(v.Registry(), err)
			}
		}
	}()
	return nil
}

// RegistryStateDegraded reports whether an adopted sequence still needs a durable write.
func (v *Verifier) RegistryStateDegraded() bool { return v.stateDirty.Load() }

// recordRegistrySequence raises the floor to the registry in force and, with a
// state path, records it for the next process.
func (v *Verifier) recordRegistrySequence() error {
	ix := v.registry.Load()
	if ix == nil {
		return nil
	}
	v.SetRegistryFloor(ix.Sequence)
	if v.statePath == "" || ix.Sequence == v.recorded {
		return nil
	}
	if err := saveRegistryState(v.statePath, v.manufacturerAuthorityID, ix.Sequence, ix.signedDigest, v.stateParent); err != nil {
		v.stateDirty.Store(true)
		return err
	}
	v.recorded = ix.Sequence
	v.stateDirty.Store(false)
	return nil
}

// fileStamp identifies what one read of the registry file found: the SHA-256
// of the bytes when they were read, otherwise (the file missing or over the
// size limit) the stat values that refused it.
type fileStamp struct {
	modTime time.Time
	size    int64
	sum     [32]byte
	read    bool
}

// same reports whether two reads found the same thing: the same bytes, or the
// same refusal.
func (s fileStamp) same(o fileStamp) bool {
	if s.read && o.read {
		return s.sum == o.sum
	}
	return s.read == o.read && s.size == o.size && s.modTime.Equal(o.modTime)
}

// readRegistryFile reads the registry file and stamps what it found. The
// stamp is returned with the error too, so a refusal can be remembered.
func readRegistryFile(path string) (fileStamp, []byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, nil, fmt.Errorf("registry: %w", err)
	}
	stamp := fileStamp{modTime: st.ModTime(), size: st.Size()}
	if st.Size() > registryMaxBytes {
		return stamp, nil, fmt.Errorf("registry %s is %d bytes, limit %d", path, st.Size(), registryMaxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return stamp, nil, fmt.Errorf("registry: %w", err)
	}
	stamp.sum, stamp.read = sha256.Sum256(data), true
	return stamp, data, nil
}

// adoptRegistry verifies data read from path and puts it in force.
func (v *Verifier) adoptRegistry(path string, data []byte) error {
	if _, err := v.LoadRegistry(data); err != nil {
		return fmt.Errorf("registry %s: %w", path, err)
	}
	return nil
}

func (v *Verifier) loadRegistryFile(path string) (fileStamp, error) {
	stamp, data, err := readRegistryFile(path)
	if err != nil {
		return stamp, err
	}
	return stamp, v.adoptRegistry(path, data)
}

// Evaluate decides what evidence proves for the authenticated observer on one
// TLS session. exported is that session's keying material for ExporterLabel.
//
// Trusted needs all of: a record signed by a pinned manufacturer key, naming
// this observer, current and not revoked in the registry, and a session proof
// from the microcontroller key the record names. Open and test records prove
// only what they say and need no proof.
func (v *Verifier) Evaluate(observerID string, e Evidence, exported []byte) (Result, error) {
	s, err := v.manufacturer.Verify(e.Record)
	if err != nil {
		return reject(ReasonSignature, err)
	}
	// The manufacturer key signs for other product lines and revisions too.
	// Only a board built as an observer, at a revision this collector serves,
	// proves anything to an observer collector. The reason label stays
	// "product"; the message names both fields so the operator looks at the
	// right one.
	allowed := false
	for _, policy := range v.products {
		allowed = allowed || policy.Allows(s)
	}
	if !allowed {
		return reject(ReasonProduct, fmt.Errorf("record is for product %d revision %d, outside the manufacturer's product policy %s", s.Product, s.BoardRevision, describeProducts(v.products)))
	}
	if s.ObserverID() != observerID {
		return reject(ReasonIdentity, fmt.Errorf("record is for observer %s, session is %s", s.ObserverID(), observerID))
	}
	fp := e.Record.Fingerprint()
	registry := v.registry.Load()
	if rejection := v.checkRegistryIndex(s, fp, registry); rejection != nil {
		return Result{Trust: identity.HardwareTrustNone}, rejection
	}
	if len(e.MCUKey) != 0 {
		if err := VerifyProof(s, e.Record, e.MCUKey, exported, e.Proof); err != nil {
			return reject(ReasonProof, err)
		}
	} else if s.Profile == ProfileTrusted {
		return reject(ReasonProofMissing, errors.New("trusted record presented without a session proof"))
	}
	result := Result{ManufacturerAuthorityID: v.manufacturerAuthorityID, Statement: s, Fingerprint: fp}
	result.CommissioningSignerSPKI = v.manufacturer.SignerFingerprint(e.Record.KeyID())
	if registry != nil {
		result.RegistrySignerSPKI = registry.SignerSPKI
	}
	switch s.Profile {
	case ProfileTrusted:
		result.Trust = identity.HardwareTrustTrusted
	case ProfileOpen:
		result.Trust = identity.HardwareTrustOpen
	default:
		result.Trust = identity.HardwareTrustTest
	}
	return result, nil
}

// checkRegistry applies the registry's three subtractive checks to a record
// that has already verified.
func (v *Verifier) checkRegistry(s Statement, fp [32]byte) *Rejection {
	return v.checkRegistryIndex(s, fp, v.registry.Load())
}

func (v *Verifier) checkRegistryIndex(s Statement, fp [32]byte, ix *RegistryIndex) *Rejection {
	if ix == nil {
		return nil
	}
	board, listed := ix.boards[s.BoardUID]
	switch {
	case !listed && v.requireEntry:
		return &Rejection{Reason: ReasonUnlisted, Err: errors.New("board is not in the registry")}
	case listed && board.status == StatusRevoked:
		return &Rejection{Reason: ReasonRevoked, Err: fmt.Errorf("board is revoked: %s", board.reason)}
	case listed && board.fingerprint != fp:
		return &Rejection{Reason: ReasonSuperseded, Err: errors.New("record is not the board's current commissioning record")}
	}
	return nil
}

// Recheck applies the registry checks again to a result Evaluate accepted
// earlier, so a long-lived session notices a registry that has since withdrawn
// or superseded its board. It can only take trust away.
func (v *Verifier) Recheck(r Result) error {
	if r.Trust == identity.HardwareTrustNone {
		return nil
	}
	if r.ManufacturerAuthorityID != v.manufacturerAuthorityID {
		return errors.New("result belongs to another manufacturer authority")
	}
	if rejection := v.checkRegistry(r.Statement, r.Fingerprint); rejection != nil {
		return rejection
	}
	return nil
}

// describeProducts renders a product policy for an error message, as
// product/revision pairs in the order configured.
func describeProducts(products []ProductPolicy) string {
	var b bytes.Buffer
	b.WriteByte('[')
	for i, p := range products {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%d/%d", p.Product, p.Revision)
	}
	b.WriteByte(']')
	return b.String()
}

// LoadKeySet reads P-256 `PUBLIC KEY` PEM files and pins them. A certificate
// is refused: a pin names the exact key, not whatever a certificate may say
// about it.
func LoadKeySet(paths []string) (*KeySet, error) {
	keys := make([]*ecdsa.PublicKey, 0, len(paths))
	for _, path := range paths {
		key, err := readPublicKey(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		keys = append(keys, key)
	}
	return NewKeySet(keys...)
}

func readPublicKey(path string) (*ecdsa.PublicKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(b)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("no PEM block")
	}
	var parsed any
	if block.Type != "PUBLIC KEY" {
		return nil, errors.New("manufacturer and registry pins require a public key, not a CA certificate")
	}
	if parsed, err = x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("key type %T: want ECDSA P-256", parsed)
	}
	return key, nil
}
