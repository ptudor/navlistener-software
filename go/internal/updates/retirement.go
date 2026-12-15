package updates

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// enrollments preflights the union before any session is accepted. Only
// Open, under the exclusive state lock, may archive or restore durable rows.
func (c Config) enrollments(apply bool) (map[string]Record, error) {
	records, err := loadRecords(c.StateFile)
	if err != nil {
		return nil, err
	}
	grants := make(map[string]bool)
	for _, principal := range c.Principals {
		for _, d := range principal.Devices {
			grants[d.key()] = true
		}
	}
	retired := make(map[string]Record)
	for key, r := range records {
		if !grants[key] {
			retired[key] = r
		}
	}
	if total := len(retired) + len(grants); total > maxDevices && !c.ArchiveRetired {
		return nil, fmt.Errorf("update state needs %d records including %d retired enrollments, limit %d. Review removed grants and enable updates.archive_retired to archive their audit histories", total, len(retired), maxDevices)
	}
	dir := c.StateFile + ".retired"
	info, err := os.Lstat(dir)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if exists && (!info.IsDir() || info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("retired update state requires a private directory")
	}
	path := func(key string) string { return filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(key)))) }
	changed := false
	if exists {
		for key := range grants {
			if _, ok := records[key]; ok {
				continue
			}
			name := path(key)
			stat, err := os.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !stat.Mode().IsRegular() {
				return nil, errors.New("invalid archived update file")
			}
			archive, err := loadRecords(name)
			if err != nil {
				return nil, fmt.Errorf("load archived enrollment: %w", err)
			}
			old, ok := archive[key]
			if len(archive) != 1 || !ok {
				return nil, errors.New("archived enrollment identity mismatch")
			}
			records[key] = old
			changed = true
		}
	}
	if c.ArchiveRetired && len(retired) > 0 {
		if apply && !exists {
			if err := os.Mkdir(dir, 0700); err != nil {
				return nil, err
			}
			parent, err := os.Open(filepath.Dir(dir))
			if err != nil {
				return nil, err
			}
			err = parent.Sync()
			parent.Close()
			if err != nil {
				return nil, err
			}
		}
		for key, r := range retired {
			if apply {
				name := path(key)
				if info, err := os.Lstat(name); err == nil {
					if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxStateBytes {
						return nil, errors.New("invalid previous enrollment archive")
					}
					data, err := os.ReadFile(name)
					if err != nil {
						return nil, err
					}
					// Preserve every prior retirement before replacing the
					// current restore point. Repeating a crash is idempotent.
					history := fmt.Sprintf("%s.%x", name, sha256.Sum256(data))
					if err := os.Link(name, history); err != nil && !errors.Is(err, os.ErrExist) {
						return nil, err
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
				if _, err := saveState(name, map[string]Record{key: r}); err != nil {
					return nil, fmt.Errorf("archive retired enrollment: %w", err)
				}
			}
			delete(records, key)
			changed = true
		}
	}
	if changed && apply {
		if _, err := saveState(c.StateFile, records); err != nil {
			return nil, fmt.Errorf("commit enrollment migration: %w", err)
		}
	}
	return records, nil
}
