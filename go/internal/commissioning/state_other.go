//go:build !unix

package commissioning

import (
	"io/fs"
	"os"
	"sync"
)

// Ownership and directory integrity are judged on Unix, where the collector
// runs; elsewhere the mode-bit check in ReadRegistryState is all there is.
func stateOwnershipError(string, fs.FileInfo) error { return nil }

func stateDirectoryError(string, fs.FileInfo) error { return nil }

var stateWriteLock sync.Mutex

func lockStateDirectory(*os.File) error { stateWriteLock.Lock(); return nil }
func unlockStateDirectory(*os.File)     { stateWriteLock.Unlock() }

// Directory sync is unavailable on the non-Unix fallback.
func syncStateDirectory(*os.File) error { return nil }
