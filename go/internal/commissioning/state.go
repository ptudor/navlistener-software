package commissioning

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ptudor/navlistener/internal/identity"
)

// registryStateMaxBytes bounds the state file before it is parsed.
const registryStateMaxBytes = 4096

// registryState is the one fact a collector must remember across restarts: the
// newest registry sequence it has adopted. LoadRegistry already refuses to move
// backwards within a process; without this, a restart forgets, and an older
// registry that still carries a valid signature could restore a withdrawn board.
type registryState struct {
	Digest                  string `json:"signed_digest,omitempty"`
	ManufacturerAuthorityID string `json:"manufacturer_authority_id"`
	RegistrySequence        uint64 `json:"registry_sequence"`
}

// Pin the provisioned parent for all leaf operations. Also check the
// configured name again before publishing or trusting the result.
type stateDirectory struct {
	*os.Root
	name string
	info fs.FileInfo
}

func openStateDirectory(path string, expected fs.FileInfo) (*stateDirectory, error) {
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("provision registry state directory %s: %w", dir, err)
	}
	d := &stateDirectory{root, dir, expected}
	if err := d.validate(); err != nil {
		root.Close()
		return nil, err
	}
	return d, nil
}

func (d *stateDirectory) validate() error {
	info, err := d.Stat(".")
	if err != nil {
		return fmt.Errorf("registry state directory: %w", err)
	}
	current, err := os.Stat(d.name)
	if err != nil || !os.SameFile(info, current) || (d.info != nil && !os.SameFile(d.info, info)) {
		return fmt.Errorf("registry state directory %s changed during use", d.name)
	}
	d.info = info
	return stateDirectoryError(d.name, info)
}

// ReadRegistryState returns the recorded sequence, or 0 when no registry has
// been adopted yet. It never writes, so a configuration check may call it.
//
// The file carries no secret, but its integrity is the point: a file another
// local account could rewrite, or rename into place, would let that account
// lower the floor. So the file must be owned by the caller and not group- or
// world-writable, and its directory must not let other accounts replace
// entries: group- or world-writable only with the sticky bit set. The
// ownership and directory checks are Unix-specific (state_unix.go).
func ReadRegistryState(path, expectedAuthorityID string) (uint64, error) {
	if !identity.ValidScopeID(expectedAuthorityID) {
		return 0, errors.New("registry state: expected manufacturer authority id is required and must be a valid scope id")
	}
	d, err := openStateDirectory(path, nil)
	if err != nil {
		return 0, err
	}
	defer d.Close()
	state, err := d.read(path, expectedAuthorityID)
	return state.RegistrySequence, err
}

func (d *stateDirectory) read(path, expectedAuthorityID string) (registryState, error) {
	name := filepath.Base(path)
	info, err := d.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return registryState{}, d.validate()
	}
	if err != nil {
		return registryState{}, fmt.Errorf("registry state: %w", err)
	}
	if !info.Mode().IsRegular() {
		return registryState{}, fmt.Errorf("registry state %s is not a regular file", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return registryState{}, fmt.Errorf("registry state %s is group- or world-writable (mode %04o)", path, info.Mode().Perm())
	}
	if err := stateOwnershipError(path, info); err != nil {
		return registryState{}, err
	}
	if info.Size() > registryStateMaxBytes {
		return registryState{}, fmt.Errorf("registry state %s is %d bytes, limit %d", path, info.Size(), registryStateMaxBytes)
	}
	f, err := d.Open(name)
	if err != nil {
		return registryState{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return registryState{}, fmt.Errorf("registry state %s changed during read", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, registryStateMaxBytes+1))
	if err != nil {
		return registryState{}, fmt.Errorf("registry state: %w", err)
	}
	var state registryState
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return registryState{}, fmt.Errorf("registry state %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return registryState{}, fmt.Errorf("registry state %s has trailing content", path)
	}
	if state.ManufacturerAuthorityID != expectedAuthorityID {
		return registryState{}, fmt.Errorf("registry state %s belongs to manufacturer authority %q, not %q", path, state.ManufacturerAuthorityID, expectedAuthorityID)
	}
	if state.RegistrySequence == 0 {
		return registryState{}, fmt.Errorf("registry state %s records no sequence", path)
	}
	if state.Digest != "" {
		b, err := hex.DecodeString(state.Digest)
		if err != nil || len(b) != 32 || hex.EncodeToString(b) != state.Digest {
			return registryState{}, fmt.Errorf("invalid registry state digest in %s", path)
		}
	}
	return state, d.validate()
}

// writeRegistryState records sequence durably: a private temporary file in the
// same directory, synced, then renamed over the old one, so a crash leaves
// either the earlier floor or the new one and never a torn file.
func writeRegistryState(path, manufacturerAuthorityID string, sequence uint64) error {
	return saveRegistryState(path, manufacturerAuthorityID, sequence, "", nil)
}

func saveRegistryState(path, manufacturerAuthorityID string, sequence uint64, signedDigest string, expected fs.FileInfo) error {
	d, err := openStateDirectory(path, expected)
	if err != nil {
		return err
	}
	defer d.Close()
	if !identity.ValidScopeID(manufacturerAuthorityID) {
		return errors.New("registry state: manufacturer authority id is required and must be a valid scope id")
	}
	dir, err := d.Open(".")
	if err != nil {
		return fmt.Errorf("registry state directory: %w", err)
	}
	defer dir.Close()
	if err := lockStateDirectory(dir); err != nil {
		return fmt.Errorf("lock registry state: %w", err)
	}
	defer unlockStateDirectory(dir)
	floor, err := d.read(path, manufacturerAuthorityID)
	if err != nil {
		return err
	}
	if sequence < floor.RegistrySequence {
		return fmt.Errorf("registry sequence %d below durable floor %d", sequence, floor.RegistrySequence)
	}
	if sequence == floor.RegistrySequence && floor.Digest != "" && floor.Digest != signedDigest {
		return fmt.Errorf("conflicting registry content at persisted sequence %d", sequence)
	}
	data, err := json.Marshal(registryState{Digest: signedDigest, ManufacturerAuthorityID: manufacturerAuthorityID, RegistrySequence: sequence})
	if err != nil {
		return fmt.Errorf("registry state: %w", err)
	}
	name := filepath.Base(path)
	temp := name + "." + rand.Text()
	tmp, err := d.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("registry state: %w", err)
	}
	defer d.Remove(temp) // a no-op once the rename has succeeded
	if _, err = tmp.Write(append(data, '\n')); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = d.validate()
		if err == nil {
			err = d.Rename(temp, name)
		}
	}
	if err != nil {
		return fmt.Errorf("registry state: %w", err)
	}
	if err := syncStateDirectory(dir); err != nil {
		return fmt.Errorf("sync registry state directory: %w", err)
	}
	return d.validate()
}
