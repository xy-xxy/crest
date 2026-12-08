package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxConfigBackups    = 10
	maxConfigBodyBytes  = 1 << 20
	configBackupTimeFmt = "20060102-150405.000"
)

var renameFile = os.Rename

// saveConfigAtomically backs up the current config file to a timestamped
// sibling (<conf>.bak.<ts>), atomically replaces confPath with body via a
// same-directory temporary file while preserving the original file mode, and
// prunes backups beyond maxConfigBackups after replacement succeeds.
func saveConfigAtomically(confPath string, body []byte) (backupBase string, err error) {
	return saveConfigAtomicallyAt(confPath, body, time.Now(), maxConfigBackups)
}

func saveConfigAtomicallyAt(confPath string, body []byte, now time.Time, keep int) (backupBase string, err error) {
	mode := os.FileMode(0600)
	existed := false
	if st, serr := os.Stat(confPath); serr != nil {
		if !os.IsNotExist(serr) {
			return "", serr
		}
	} else {
		if st.IsDir() {
			return "", fmt.Errorf("config path %s is a directory", confPath)
		}
		mode = st.Mode().Perm()
		existed = true
	}

	var bakPath string
	if existed {
		old, rerr := os.ReadFile(confPath)
		if rerr != nil {
			return "", rerr
		}
		bakPath = nextConfigBackupPath(confPath, now)
		if werr := writeFileAtomic(bakPath, old, mode); werr != nil {
			return "", fmt.Errorf("backup config: %w", werr)
		}
		backupBase = filepath.Base(bakPath)
	}

	if err := writeFileAtomic(confPath, body, mode); err != nil {
		if bakPath != "" {
			_ = os.Remove(bakPath)
		}
		return "", err
	}
	if bakPath != "" {
		pruneConfigBackups(confPath, keep)
	}
	return backupBase, nil
}

// writeFileAtomic writes data to a temporary file in target's directory, syncs
// and closes it, then renames it over target. Closing before Rename is
// required on Windows/Win7 where open files cannot be moved.
func writeFileAtomic(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".crest-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if mode != 0 {
		_ = tmp.Chmod(mode)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameFile(tmpName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func nextConfigBackupPath(confPath string, now time.Time) string {
	dir := filepath.Dir(confPath)
	basePrefix := filepath.Base(confPath) + ".bak."
	ts := now.In(time.Local).Format(configBackupTimeFmt)
	samePrefix := basePrefix + ts
	prefix := confPath + ".bak." + ts

	entries, err := os.ReadDir(dir)
	if err != nil {
		if _, serr := os.Lstat(prefix); serr != nil {
			return prefix
		}
		for i := 1; ; i++ {
			cand := fmt.Sprintf("%s-%d", prefix, i)
			if _, serr := os.Lstat(cand); serr != nil {
				return cand
			}
		}
	}

	found := false
	maxSeq := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, samePrefix) {
			continue
		}
		_, seq, ok := parseConfigBackup(name, basePrefix)
		if !ok {
			continue
		}
		if !found || seq > maxSeq {
			found = true
			maxSeq = seq
		}
	}
	if !found {
		return prefix
	}
	return fmt.Sprintf("%s-%d", prefix, maxSeq+1)
}

type configBackup struct {
	name string
	path string
	ts   time.Time
	seq  int
}

func pruneConfigBackups(confPath string, keep int) {
	if keep <= 0 {
		return
	}
	dir := filepath.Dir(confPath)
	prefix := filepath.Base(confPath) + ".bak."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var backups []configBackup
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ts, seq, ok := parseConfigBackup(e.Name(), prefix)
		if !ok {
			continue
		}
		backups = append(backups, configBackup{
			name: e.Name(),
			path: filepath.Join(dir, e.Name()),
			ts:   ts,
			seq:  seq,
		})
	}
	if len(backups) <= keep {
		return
	}
	sort.Slice(backups, func(i, j int) bool {
		if !backups[i].ts.Equal(backups[j].ts) {
			return backups[i].ts.After(backups[j].ts)
		}
		return backups[i].seq > backups[j].seq
	})
	for _, b := range backups[keep:] {
		_ = os.Remove(b.path)
	}
}

func parseConfigBackup(name, prefix string) (time.Time, int, bool) {
	if !strings.HasPrefix(name, prefix) {
		return time.Time{}, 0, false
	}
	rest := name[len(prefix):]
	seq := 0
	if len(rest) > len(configBackupTimeFmt) && rest[len(configBackupTimeFmt)] == '-' {
		seqStr := rest[len(configBackupTimeFmt)+1:]
		if len(seqStr) == 0 || seqStr[0] < '1' || seqStr[0] > '9' {
			return time.Time{}, 0, false
		}
		for i := 1; i < len(seqStr); i++ {
			if seqStr[i] < '0' || seqStr[i] > '9' {
				return time.Time{}, 0, false
			}
		}
		const maxInt = int(^uint(0) >> 1)
		n, err := strconv.Atoi(seqStr)
		if err != nil || n <= 0 || n >= maxInt {
			return time.Time{}, 0, false
		}
		seq = n
		rest = rest[:len(configBackupTimeFmt)]
	}
	if len(rest) != len(configBackupTimeFmt) {
		return time.Time{}, 0, false
	}
	ts, err := time.ParseInLocation(configBackupTimeFmt, rest, time.Local)
	if err != nil {
		return time.Time{}, 0, false
	}
	return ts, seq, true
}
