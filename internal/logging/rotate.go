package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxSize is the built-in per-file rotation threshold (50 MiB).
	DefaultMaxSize int64 = 50 << 20
	// DefaultMaxBackups is the default number of rotated backups retained per log file.
	DefaultMaxBackups = 10
	// DefaultMaxAge is the default retention window for rotated backups (30 days).
	DefaultMaxAge = 30 * 24 * time.Hour

	backupTimeLayout    = "20060102-150405.000"
	maxBackupSeq        = int(^uint(0)>>1) - 1
	renameRetryCooldown = time.Second
)

// RotateOptions controls built-in size-based log rotation.
type RotateOptions struct {
	// MaxSize is the maximum size in bytes before rotating. <= 0 disables rotation.
	MaxSize int64
	// MaxBackups is the maximum number of rotated files to keep. <= 0 keeps all.
	MaxBackups int
	// MaxAge is the maximum age of rotated files to keep. <= 0 disables age pruning.
	MaxAge time.Duration
}

// DefaultRotateOptions returns the default rotation policy used when no
// explicit log_rotate configuration is provided.
func DefaultRotateOptions() RotateOptions {
	return RotateOptions{
		MaxSize:    DefaultMaxSize,
		MaxBackups: DefaultMaxBackups,
		MaxAge:     DefaultMaxAge,
	}
}

// RotatingFile is a concurrency-safe, size-rotating log file writer that also
// supports nginx-style Reopen. Before renaming, the active handle is closed so
// rotation works cleanly under Windows/Win7 file-locking semantics.
type RotatingFile struct {
	mu         sync.Mutex
	path       string
	opts       RotateOptions
	f          *os.File
	size       int64
	closed     bool
	retryAfter time.Time
	now        func() time.Time
}

// OpenRotatingFile opens path for appending with built-in rotation.
func OpenRotatingFile(path string, opts RotateOptions) (*RotatingFile, error) {
	rf := &RotatingFile{
		path: path,
		opts: opts,
		now:  time.Now,
	}
	if err := rf.openLocked(); err != nil {
		return nil, err
	}
	return rf, nil
}

// SetOptions updates the rotation thresholds in place (used after loading or
// reloading configuration for process-level logs such as console.log).
func (r *RotatingFile) SetOptions(opts RotateOptions) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.opts = opts
	r.retryAfter = time.Time{}
	r.mu.Unlock()
}

// Write appends p to the log file, rotating first when the write would push a
// non-empty file over MaxSize.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return 0, os.ErrClosed
	}
	if r.f == nil {
		if err := r.openLocked(); err != nil {
			return 0, err
		}
	}
	if r.opts.MaxSize > 0 && r.size > 0 && r.size+int64(len(p)) > r.opts.MaxSize {
		if r.retryAfter.IsZero() || !r.now().Before(r.retryAfter) {
			// Re-check actual file size before rotating so an external truncate
			// (e.g. the admin UI's "清空" action) resets our counter instead of
			// rotating a tiny file.
			if fi, err := r.f.Stat(); err == nil {
				r.size = fi.Size()
			}
			if r.size > 0 && r.size+int64(len(p)) > r.opts.MaxSize {
				r.rotateLocked()
				if r.f == nil {
					if err := r.openLocked(); err != nil {
						return 0, err
					}
				}
			} else {
				r.retryAfter = time.Time{}
			}
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// Reopen closes and reopens the backing file so an external rotator can move
// it aside, mirroring nginx's "reopen" signal.
func (r *RotatingFile) Reopen() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = false
	r.retryAfter = time.Time{}
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
	return r.openLocked()
}

// Close closes the underlying file handle and prevents subsequent Write calls
// from reopening the file unless Reopen is explicitly invoked.
func (r *RotatingFile) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

func (r *RotatingFile) openLocked() error {
	f, err := openLogFile(r.path)
	if err != nil {
		return err
	}
	var size int64
	if fi, err := f.Stat(); err == nil {
		size = fi.Size()
	}
	r.f = f
	r.size = size
	return nil
}

func (r *RotatingFile) rotateLocked() {
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
	backup := r.nextBackupPathLocked()
	if err := os.Rename(r.path, backup); err != nil {
		// On Windows an external reader may briefly prevent rename; reopen the
		// active file and back off briefly so high-rate writes do not thrash
		// close/rename/open on every log line.
		r.retryAfter = r.now().Add(renameRetryCooldown)
		_ = r.openLocked()
		return
	}
	r.retryAfter = time.Time{}
	_ = r.openLocked()
	r.cleanupLocked()
}

func (r *RotatingFile) nextBackupPathLocked() string {
	dir := filepath.Dir(r.path)
	base := filepath.Base(r.path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	ts := r.now().In(time.Local).Format(backupTimeLayout)

	entries, err := os.ReadDir(dir)
	if err != nil {
		// Directory listing failed (e.g. execute-only permissions); probe safely.
		cand := filepath.Join(dir, stem+"-"+ts+ext)
		if _, statErr := os.Stat(cand); statErr != nil {
			return cand
		}
		for seq := 1; seq <= maxBackupSeq; seq++ {
			cand = filepath.Join(dir, fmt.Sprintf("%s-%s-%d%s", stem, ts, seq, ext))
			if _, statErr := os.Stat(cand); statErr != nil {
				return cand
			}
		}
		return cand
	}

	maxSeq := -1
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		tsPart, seq, ok := splitBackupName(e.Name(), stem, ext)
		if !ok || tsPart != ts {
			continue
		}
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	if maxSeq < 0 {
		return filepath.Join(dir, stem+"-"+ts+ext)
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%s-%d%s", stem, ts, maxSeq+1, ext))
}

type rotatedBackup struct {
	name string
	path string
	ts   time.Time
	seq  int
}

func (r *RotatingFile) cleanupLocked() {
	if r.opts.MaxBackups <= 0 && r.opts.MaxAge <= 0 {
		return
	}
	dir := filepath.Dir(r.path)
	base := filepath.Base(r.path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var backups []rotatedBackup
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ts, seq, ok := parseBackupName(e.Name(), stem, ext)
		if !ok {
			continue
		}
		backups = append(backups, rotatedBackup{
			name: e.Name(),
			path: filepath.Join(dir, e.Name()),
			ts:   ts,
			seq:  seq,
		})
	}
	if len(backups) == 0 {
		return
	}
	// Newest first: later timestamp wins; within the same millisecond a larger
	// numeric sequence suffix is newer (seq 0 is the initial unsuffixed backup).
	sort.Slice(backups, func(i, j int) bool {
		if !backups[i].ts.Equal(backups[j].ts) {
			return backups[i].ts.After(backups[j].ts)
		}
		if backups[i].seq != backups[j].seq {
			return backups[i].seq > backups[j].seq
		}
		return backups[i].name > backups[j].name
	})

	var cutoff time.Time
	if r.opts.MaxAge > 0 {
		cutoff = r.now().Add(-r.opts.MaxAge)
	}
	for i, b := range backups {
		tooMany := r.opts.MaxBackups > 0 && i >= r.opts.MaxBackups
		tooOld := r.opts.MaxAge > 0 && b.ts.Before(cutoff)
		if tooMany || tooOld {
			_ = os.Remove(b.path)
		}
	}
}

// parseBackupName extracts the timestamp and collision sequence from
// "<stem>-<ts>[-<seq>]<ext>". Unsuffixed backups have seq == 0; "-<seq>" must
// be a positive integer without leading zeros.
func parseBackupName(name, stem, ext string) (time.Time, int, bool) {
	tsPart, seq, ok := splitBackupName(name, stem, ext)
	if !ok || !isBackupTimestampDigits(tsPart) {
		return time.Time{}, 0, false
	}
	ts, err := time.ParseInLocation(backupTimeLayout, tsPart, time.Local)
	if err != nil {
		return time.Time{}, 0, false
	}
	return ts, seq, true
}

func splitBackupName(name, stem, ext string) (string, int, bool) {
	prefix := stem + "-"
	if len(name) < len(prefix)+len(backupTimeLayout)+len(ext) {
		return "", 0, false
	}
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ext) {
		return "", 0, false
	}
	mid := name[len(prefix) : len(name)-len(ext)]
	if len(mid) == len(backupTimeLayout) {
		return mid, 0, true
	}
	if mid[len(backupTimeLayout)] != '-' {
		return "", 0, false
	}
	seqStr := mid[len(backupTimeLayout)+1:]
	if len(seqStr) == 0 || seqStr[0] < '1' || seqStr[0] > '9' {
		return "", 0, false
	}
	for i := 1; i < len(seqStr); i++ {
		if seqStr[i] < '0' || seqStr[i] > '9' {
			return "", 0, false
		}
	}
	seq, err := strconv.Atoi(seqStr)
	if err != nil || seq <= 0 || seq > maxBackupSeq {
		return "", 0, false
	}
	return mid[:len(backupTimeLayout)], seq, true
}

func isBackupTimestampDigits(s string) bool {
	if len(s) != len(backupTimeLayout) {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch i {
		case 8:
			if s[i] != '-' {
				return false
			}
		case 15:
			if s[i] != '.' {
				return false
			}
		default:
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
	}
	return true
}
