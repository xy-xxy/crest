package logging

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func listRotatedBackups(t *testing.T, dir, stem, ext string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, _, ok := parseBackupName(e.Name(), stem, ext); ok {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestRotatingFileSizeAndMaxBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")

	// Unrelated file with similar prefix must never be touched by pruning.
	unrelated := filepath.Join(dir, "access-manual.log")
	if err := os.WriteFile(unrelated, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}

	cur := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)
	rf, err := OpenRotatingFile(path, RotateOptions{
		MaxSize:    20,
		MaxBackups: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	rf.now = func() time.Time {
		cur = cur.Add(time.Second)
		return cur
	}

	// Write 5 lines of 12 bytes each: line 1 stays (12B), lines 2..5 each trigger rotation.
	for i := 0; i < 5; i++ {
		if _, err := rf.Write([]byte("01234567890\n")); err != nil {
			t.Fatal(err)
		}
	}

	backups := listRotatedBackups(t, dir, "access", ".log")
	if len(backups) != 2 {
		t.Fatalf("backups = %v (len %d), want 2", backups, len(backups))
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file should not be pruned: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "01234567890\n" {
		t.Fatalf("active file = %q, want last line only", string(data))
	}
}

func TestRotatingFileMaxAge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	cur := base
	rf, err := OpenRotatingFile(path, RotateOptions{
		MaxSize: 10,
		MaxAge:  48 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	rf.now = func() time.Time { return cur }

	// First write at day 0.
	if _, err := rf.Write([]byte("line-day0\n")); err != nil {
		t.Fatal(err)
	}
	// Trigger rotation at day 1 (backup timestamp = day 1).
	cur = base.Add(24 * time.Hour)
	if _, err := rf.Write([]byte("line-day1\n")); err != nil {
		t.Fatal(err)
	}
	// Trigger rotation at day 5 (cutoff = day 3, so day 1 backup must be pruned, day 5 kept).
	cur = base.Add(5 * 24 * time.Hour)
	if _, err := rf.Write([]byte("line-day5\n")); err != nil {
		t.Fatal(err)
	}

	backups := listRotatedBackups(t, dir, "error", ".log")
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want 1 surviving backup", backups)
	}
	if !strings.Contains(backups[0], "20261206") {
		t.Fatalf("wrong backup survived: %s", backups[0])
	}
}

func TestRotatingFileExternalTruncateResetsSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "console.log")

	rf, err := OpenRotatingFile(path, RotateOptions{MaxSize: 20, MaxBackups: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	if _, err := rf.Write([]byte("123456789012345\n")); err != nil { // 16 bytes
		t.Fatal(err)
	}
	// Simulate admin UI "清空" truncating the file in place.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	// Writing 10 bytes should see on-disk size == 0 and NOT rotate.
	if _, err := rf.Write([]byte("after-clr\n")); err != nil {
		t.Fatal(err)
	}
	if backups := listRotatedBackups(t, dir, "console", ".log"); len(backups) != 0 {
		t.Fatalf("external truncate caused spurious rotation: %v", backups)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "after-clr\n" {
		t.Fatalf("active file = %q, want %q", got, "after-clr\n")
	}
}

func TestRotatingFileReopenAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	rf, err := OpenRotatingFile(path, RotateOptions{MaxSize: 128, MaxBackups: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	if _, err := rf.Write([]byte("before\n")); err != nil {
		t.Fatal(err)
	}
	// External logrotate style move + reopen (close first on Windows isn't needed on unix,
	// so test Reopen via close-free reopen semantics on unix and verify new file creation).
	moved := filepath.Join(dir, "app.log.ext")
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := rf.Reopen(); err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	oldData, _ := os.ReadFile(moved)
	newData, _ := os.ReadFile(path)
	if string(oldData) != "before\n" || string(newData) != "after\n" {
		t.Fatalf("reopen mismatch: old=%q new=%q", oldData, newData)
	}

	// Concurrent writes + Reopen must be race-free.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				_, _ = rf.Write([]byte("concurrent-log-entry-0123456789\n"))
				if i%10 == 0 {
					_ = rf.Reopen()
				}
			}
		}()
	}
	wg.Wait()
}

func TestAccessAndErrorLogRotate(t *testing.T) {
	dir := t.TempDir()
	accPath := filepath.Join(dir, "acc.log")
	errPath := filepath.Join(dir, "err.log")
	opts := RotateOptions{MaxSize: 30, MaxBackups: 2}

	al, err := OpenAccessWithRotate(accPath, "$request $status", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer al.Close()
	for i := 0; i < 6; i++ {
		al.Log(AccessRecord{Request: "GET /hello-world HTTP/1.1", Status: 200, Time: time.Now()})
	}
	if bs := listRotatedBackups(t, dir, "acc", ".log"); len(bs) == 0 || len(bs) > 2 {
		t.Fatalf("access log backups = %v, want 1..2", bs)
	}

	el, err := OpenErrorWithRotate(errPath, LevelInfo, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	for i := 0; i < 6; i++ {
		el.Logf(LevelError, "something happened %d", i)
	}
	if bs := listRotatedBackups(t, dir, "err", ".log"); len(bs) == 0 || len(bs) > 2 {
		t.Fatalf("error log backups = %v, want 1..2", bs)
	}
}

func TestRotatingFileDisabledAndOversizeFirstWrite(t *testing.T) {
	dir := t.TempDir()

	// MaxSize <= 0 disables rotation completely.
	disabledPath := filepath.Join(dir, "disabled.log")
	rfOff, err := OpenRotatingFile(disabledPath, RotateOptions{MaxSize: 0, MaxBackups: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer rfOff.Close()
	for i := 0; i < 20; i++ {
		if _, err := rfOff.Write([]byte("01234567890123456789\n")); err != nil {
			t.Fatal(err)
		}
	}
	if bs := listRotatedBackups(t, dir, "disabled", ".log"); len(bs) != 0 {
		t.Fatalf("disabled rotation created backups: %v", bs)
	}

	// An empty file receiving a single write larger than MaxSize must not create
	// an empty 0-byte backup; the subsequent write rotates the oversized record.
	bigPath := filepath.Join(dir, "big.log")
	rfBig, err := OpenRotatingFile(bigPath, RotateOptions{MaxSize: 10, MaxBackups: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer rfBig.Close()
	bigLine := "this-single-line-exceeds-ten-bytes\n"
	if _, err := rfBig.Write([]byte(bigLine)); err != nil {
		t.Fatal(err)
	}
	if bs := listRotatedBackups(t, dir, "big", ".log"); len(bs) != 0 {
		t.Fatalf("oversize first write on empty file created spurious backup: %v", bs)
	}
	if _, err := rfBig.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	bs := listRotatedBackups(t, dir, "big", ".log")
	if len(bs) != 1 {
		t.Fatalf("expected 1 backup after second write, got %v", bs)
	}
	bakData, err := os.ReadFile(filepath.Join(dir, bs[0]))
	if err != nil || string(bakData) != bigLine {
		t.Fatalf("backup content = %q, err=%v; want %q", bakData, err, bigLine)
	}
	activeData, err := os.ReadFile(bigPath)
	if err != nil || string(activeData) != "second\n" {
		t.Fatalf("active content = %q, err=%v; want %q", activeData, err, "second\n")
	}
}

func TestRotatingFileCombinedMaxBackupsAndMaxAge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "combo.log")

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	cur := base
	rf, err := OpenRotatingFile(path, RotateOptions{
		MaxSize:    8,
		MaxBackups: 3,
		MaxAge:     48 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	rf.now = func() time.Time { return cur }

	// Seed active file at day 0.
	if _, err := rf.Write([]byte("day0-rec\n")); err != nil {
		t.Fatal(err)
	}
	// Rotate at day 1 (age at day 5 = 4d > 48h -> pruned by MaxAge).
	cur = base.Add(24 * time.Hour)
	if _, err := rf.Write([]byte("day1-rec\n")); err != nil {
		t.Fatal(err)
	}
	// Rotate at day 4 (within 48h at day 5).
	cur = base.Add(4 * 24 * time.Hour)
	if _, err := rf.Write([]byte("day4-rec\n")); err != nil {
		t.Fatal(err)
	}
	// Rotate at day 5 (within 48h). Only 2 non-expired backups survive (day 4, day 5).
	cur = base.Add(5 * 24 * time.Hour)
	if _, err := rf.Write([]byte("day5-rec\n")); err != nil {
		t.Fatal(err)
	}
	bs := listRotatedBackups(t, dir, "combo", ".log")
	if len(bs) != 2 {
		t.Fatalf("after MaxAge prune: backups = %v, want 2", bs)
	}
	for _, b := range bs {
		if strings.Contains(b, "20261202") {
			t.Fatalf("expired day-1 backup survived: %s", b)
		}
	}

	// Two more rotations within the same hour push count to 4 -> MaxBackups=3 prunes oldest (day 4).
	cur = cur.Add(time.Minute)
	if _, err := rf.Write([]byte("day5-b1!\n")); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	if _, err := rf.Write([]byte("day5-b2!\n")); err != nil {
		t.Fatal(err)
	}
	bs = listRotatedBackups(t, dir, "combo", ".log")
	if len(bs) != 3 {
		t.Fatalf("after MaxBackups prune: backups = %v, want 3", bs)
	}
	for _, b := range bs {
		if strings.Contains(b, "20261205") {
			t.Fatalf("oldest day-4 backup should have been pruned by MaxBackups: %v", bs)
		}
	}
}

func TestRotatingFileSetOptionsRuntimeUpdate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "console.log")

	// Start with rotation disabled (like reload toggling log_rotate on).
	rf, err := OpenRotatingFile(path, RotateOptions{MaxSize: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	if _, err := rf.Write([]byte("01234567890123456789\n")); err != nil {
		t.Fatal(err)
	}
	if bs := listRotatedBackups(t, dir, "console", ".log"); len(bs) != 0 {
		t.Fatalf("unexpected rotation while disabled: %v", bs)
	}

	// Enable rotation dynamically.
	rf.SetOptions(RotateOptions{MaxSize: 15, MaxBackups: 2})
	if _, err := rf.Write([]byte("trigger-rotate\n")); err != nil {
		t.Fatal(err)
	}
	if bs := listRotatedBackups(t, dir, "console", ".log"); len(bs) != 1 {
		t.Fatalf("expected 1 backup after SetOptions enabled rotation, got %v", bs)
	}

	// Disable again dynamically.
	rf.SetOptions(RotateOptions{})
	if _, err := rf.Write([]byte("no-more-rotation-even-when-large\n")); err != nil {
		t.Fatal(err)
	}
	if bs := listRotatedBackups(t, dir, "console", ".log"); len(bs) != 1 {
		t.Fatalf("expected backup count to stay 1 after disabling rotation, got %v", bs)
	}
}

// TestRotatingFileSameMillisecondPruningKeepsNewest verifies that when multiple
// rotations occur within the same millisecond (producing <stem>-<ts><ext> and
// <stem>-<ts>-1<ext>, ...), MaxBackups pruning retains the NEWEST backup rather
// than deleting it due to ASCII ordering ('.' > '-') or suffix reuse.
func TestRotatingFileSameMillisecondPruningKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")

	fixed := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)
	rf, err := OpenRotatingFile(path, RotateOptions{
		MaxSize:    10,
		MaxBackups: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	rf.now = func() time.Time { return fixed }

	if _, err := rf.Write([]byte("older-log!\n")); err != nil {
		t.Fatal(err)
	}
	// Triggers rotation 1 -> "older-log!\n" moved to backup #1.
	if _, err := rf.Write([]byte("newer-log!\n")); err != nil {
		t.Fatal(err)
	}
	// Triggers rotation 2 in the SAME millisecond -> "newer-log!\n" moved to backup #2;
	// with MaxBackups=1, backup #1 ("older-log!\n") must be pruned and backup #2 must survive.
	if _, err := rf.Write([]byte("active-ok!\n")); err != nil {
		t.Fatal(err)
	}

	bs := listRotatedBackups(t, dir, "access", ".log")
	if len(bs) != 1 {
		t.Fatalf("backups = %v, want 1", bs)
	}
	got, err := os.ReadFile(filepath.Join(dir, bs[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "newer-log!\n" {
		t.Fatalf("surviving backup %s contains %q, want newest rotated content %q", bs[0], string(got), "newer-log!\n")
	}
}

func TestRotatingFileSameMillisecondManyRotationsNumericOrder(t *testing.T) {
	fixed := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)
	ts := fixed.Format(backupTimeLayout)

	t.Run("coexisting_-2_and_-10", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")

		// MaxBackups=9 keeps -2 and -10 on disk simultaneously at rotations 11..12,
		// directly testing numeric ordering (-10 newer than -2) and non-reuse of
		// pruned lower suffixes.
		rf, err := OpenRotatingFile(path, RotateOptions{
			MaxSize:    6,
			MaxBackups: 9,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		rf.now = func() time.Time { return fixed }

		// 15 writes of 7 bytes each -> 14 rotations (producing seq 0..13).
		for i := 0; i < 15; i++ {
			line := fmt.Sprintf("rec-%02d\n", i)
			if _, err := rf.Write([]byte(line)); err != nil {
				t.Fatal(err)
			}
		}

		bs := listRotatedBackups(t, dir, "access", ".log")
		if len(bs) != 9 {
			t.Fatalf("backups = %v (len %d), want 9", bs, len(bs))
		}
		if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("access-%s-2.log", ts))); !os.IsNotExist(err) {
			t.Fatalf("older -2 backup should have been pruned, stat err = %v", err)
		}
		for seq := 5; seq <= 13; seq++ {
			name := fmt.Sprintf("access-%s-%d.log", ts, seq)
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("expected surviving backup %s: %v (all=%v)", name, err, bs)
			}
			want := fmt.Sprintf("rec-%02d\n", seq)
			if string(got) != want {
				t.Fatalf("backup %s = %q, want %q", name, string(got), want)
			}
		}
		active, err := os.ReadFile(path)
		if err != nil || string(active) != "rec-14\n" {
			t.Fatalf("active = %q (err=%v), want %q", string(active), err, "rec-14\n")
		}
	})

	t.Run("beyond_1000_no_cap", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")

		seed := filepath.Join(dir, fmt.Sprintf("access-%s-1005.log", ts))
		if err := os.WriteFile(seed, []byte("seed-1005\n"), 0644); err != nil {
			t.Fatal(err)
		}

		rf, err := OpenRotatingFile(path, RotateOptions{
			MaxSize:    6,
			MaxBackups: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		rf.now = func() time.Time { return fixed }

		for i := 0; i < 3; i++ {
			if _, err := rf.Write([]byte(fmt.Sprintf("new-%02d\n", i))); err != nil {
				t.Fatal(err)
			}
		}

		bs := listRotatedBackups(t, dir, "access", ".log")
		if len(bs) != 2 {
			t.Fatalf("backups = %v, want 2", bs)
		}
		for idx, seq := range []int{1006, 1007} {
			name := fmt.Sprintf("access-%s-%d.log", ts, seq)
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("missing backup %s: %v (all=%v)", name, err, bs)
			}
			want := fmt.Sprintf("new-%02d\n", idx)
			if string(got) != want {
				t.Fatalf("backup %s = %q, want %q", name, string(got), want)
			}
		}
	})
}

func TestRotatingFileSameMillisecondNoExtension(t *testing.T) {
	fixed := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)
	ts := fixed.Format(backupTimeLayout)

	t.Run("max_backups_1_multiple_rotations", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access")

		rf, err := OpenRotatingFile(path, RotateOptions{
			MaxSize:    6,
			MaxBackups: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		rf.now = func() time.Time { return fixed }

		// 4 writes -> 3 rotations in the same millisecond without file extension.
		for i := 0; i < 4; i++ {
			if _, err := rf.Write([]byte(fmt.Sprintf("rec-%02d\n", i))); err != nil {
				t.Fatal(err)
			}
		}

		bs := listRotatedBackups(t, dir, "access", "")
		if len(bs) != 1 {
			t.Fatalf("backups = %v, want 1", bs)
		}
		wantName := fmt.Sprintf("access-%s-2", ts)
		if bs[0] != wantName {
			t.Fatalf("surviving backup = %s, want %s", bs[0], wantName)
		}
		got, err := os.ReadFile(filepath.Join(dir, bs[0]))
		if err != nil || string(got) != "rec-02\n" {
			t.Fatalf("surviving backup content = %q (err=%v), want %q", string(got), err, "rec-02\n")
		}
	})

	t.Run("13_rotations_with_decoys", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access")

		decoys := []string{
			"access-manual",
			fmt.Sprintf("access-%s-0", ts),
			fmt.Sprintf("access-%s-01", ts),
			fmt.Sprintf("access-%s.bak", ts),
		}
		for _, d := range decoys {
			if err := os.WriteFile(filepath.Join(dir, d), []byte("keep"), 0644); err != nil {
				t.Fatal(err)
			}
		}

		rf, err := OpenRotatingFile(path, RotateOptions{
			MaxSize:    6,
			MaxBackups: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		rf.now = func() time.Time { return fixed }

		// 14 writes -> 13 rotations (seq 0..12) on extension-less "access".
		for i := 0; i < 14; i++ {
			if _, err := rf.Write([]byte(fmt.Sprintf("rec-%02d\n", i))); err != nil {
				t.Fatal(err)
			}
		}

		bs := listRotatedBackups(t, dir, "access", "")
		if len(bs) != 3 {
			t.Fatalf("backups = %v (len %d), want 3", bs, len(bs))
		}
		for _, seq := range []int{10, 11, 12} {
			name := fmt.Sprintf("access-%s-%d", ts, seq)
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("missing backup %s: %v (all=%v)", name, err, bs)
			}
			want := fmt.Sprintf("rec-%02d\n", seq)
			if string(got) != want {
				t.Fatalf("backup %s = %q, want %q", name, string(got), want)
			}
		}
		active, err := os.ReadFile(path)
		if err != nil || string(active) != "rec-13\n" {
			t.Fatalf("active = %q (err=%v), want %q", string(active), err, "rec-13\n")
		}
		for _, d := range decoys {
			if _, err := os.Stat(filepath.Join(dir, d)); err != nil {
				t.Fatalf("decoy %s should not be touched: %v", d, err)
			}
		}
	})
}

func TestParseBackupNameValidation(t *testing.T) {
	cases := []struct {
		name    string
		stem    string
		ext     string
		wantSeq int
		wantOK  bool
	}{
		{"access-20261203-100000.000.log", "access", ".log", 0, true},
		{"access-20261203-100000.000-1.log", "access", ".log", 1, true},
		{"access-20261203-100000.000-10.log", "access", ".log", 10, true},
		{"access-20261203-100000.000-1234.log", "access", ".log", 1234, true},
		{"access-20261203-100000.000", "access", "", 0, true},
		{"access-20261203-100000.000-12", "access", "", 12, true},
		// Rejections: zero, leading zero, empty suffix, signs, non-digits, bad ts, short names.
		{"access-20261203-100000.000-0.log", "access", ".log", 0, false},
		{"access-20261203-100000.000-00.log", "access", ".log", 0, false},
		{"access-20261203-100000.000-01.log", "access", ".log", 0, false},
		{"access-20261203-100000.000-.log", "access", ".log", 0, false},
		{"access-20261203-100000.000--1.log", "access", ".log", 0, false},
		{"access-20261203-100000.000-+1.log", "access", ".log", 0, false},
		{"access-20261203-100000.000-1a.log", "access", ".log", 0, false},
		{"access-20261203-100000,000.log", "access", ".log", 0, false},
		{"access-20260230-100000.000.log", "access", ".log", 0, false},
		{"access-20261203-100000.000.bak", "access", "", 0, false},
		{"access", "access", "", 0, false},
		{"a-.log", "a.log", ".log", 0, false},
	}
	for _, tc := range cases {
		_, seq, ok := parseBackupName(tc.name, tc.stem, tc.ext)
		if ok != tc.wantOK || (ok && seq != tc.wantSeq) {
			t.Errorf("parseBackupName(%q, %q, %q) = (_, %d, %v), want (_, %d, %v)",
				tc.name, tc.stem, tc.ext, seq, ok, tc.wantSeq, tc.wantOK)
		}
	}
}

func TestSplitAccessAndErrorLogConcurrentRace(t *testing.T) {
	dir := t.TempDir()
	opts := RotateOptions{MaxSize: 120, MaxBackups: 3}

	sal, err := OpenSplitWithRotate(
		filepath.Join(dir, "success.log"),
		filepath.Join(dir, "error.log"),
		"$request $status",
		opts,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sal.Close()

	el, err := OpenErrorWithRotate(filepath.Join(dir, "proc.log"), LevelInfo, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				status := 200
				if i%2 == 1 {
					status = 502
				}
				sal.Log(AccessRecord{Request: "GET /race-check HTTP/1.1", Status: status, Time: time.Now()})
				el.Logf(LevelWarn, "worker=%d iter=%d", id, i)
				if i%10 == 0 {
					_ = sal.Reopen()
					_ = el.Reopen()
				}
			}
		}(g)
	}
	wg.Wait()

	if bs := listRotatedBackups(t, dir, "success", ".log"); len(bs) == 0 || len(bs) > 3 {
		t.Errorf("success.log backups = %v, want 1..3", bs)
	}
	if bs := listRotatedBackups(t, dir, "error", ".log"); len(bs) == 0 || len(bs) > 3 {
		t.Errorf("error.log backups = %v, want 1..3", bs)
	}
	if bs := listRotatedBackups(t, dir, "proc", ".log"); len(bs) == 0 || len(bs) > 3 {
		t.Errorf("proc.log backups = %v, want 1..3", bs)
	}
}

func TestRotatingFileWriteAfterCloseDoesNotReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	rf, err := OpenRotatingFile(path, RotateOptions{MaxSize: 64, MaxBackups: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	if _, err := rf.Write([]byte("initial\n")); err != nil {
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}
	// Second Close must be a safe no-op.
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}

	moved := filepath.Join(dir, "app.log.moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}

	n, err := rf.Write([]byte("late-write\n"))
	if n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after Close = (%d, %v), want (0, os.ErrClosed)", n, err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if wn, werr := rf.Write([]byte("concurrent-late\n")); wn != 0 || !errors.Is(werr, os.ErrClosed) {
					t.Errorf("concurrent Write after Close = (%d, %v), want (0, os.ErrClosed)", wn, werr)
				}
			}
		}()
	}
	wg.Wait()

	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("closed RotatingFile recreated %s on late write (stat err = %v)", path, statErr)
	}

	// Explicit Reopen must clear closed state and resume normal logging.
	if err := rf.Reopen(); err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Write([]byte("after-reopen\n")); err != nil {
		t.Fatal(err)
	}
	oldData, err := os.ReadFile(moved)
	if err != nil || string(oldData) != "initial\n" {
		t.Fatalf("moved file = %q (err=%v), want %q", string(oldData), err, "initial\n")
	}
	newData, err := os.ReadFile(path)
	if err != nil || string(newData) != "after-reopen\n" {
		t.Fatalf("reopened file = %q (err=%v), want %q", string(newData), err, "after-reopen\n")
	}
}

func TestLoggersWriteAfterCloseNoPanicNoReopen(t *testing.T) {
	t.Run("file_backed", func(t *testing.T) {
		dir := t.TempDir()
		accPath := filepath.Join(dir, "acc.log")
		succPath := filepath.Join(dir, "success.log")
		failPath := filepath.Join(dir, "fail.log")
		errPath := filepath.Join(dir, "err.log")
		opts := RotateOptions{MaxSize: 32, MaxBackups: 2}

		al, err := OpenAccessWithRotate(accPath, "$request $status", opts)
		if err != nil {
			t.Fatal(err)
		}
		sal, err := OpenSplitWithRotate(succPath, failPath, "$request $status", opts)
		if err != nil {
			t.Fatal(err)
		}
		el, err := OpenErrorWithRotate(errPath, LevelInfo, opts)
		if err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		al.Log(AccessRecord{Request: "GET /ok HTTP/1.1", Status: 200, Time: now})
		sal.Log(AccessRecord{Request: "GET /ok HTTP/1.1", Status: 200, Time: now})
		sal.Log(AccessRecord{Request: "GET /bad HTTP/1.1", Status: 502, Time: now})
		el.Logf(LevelError, "initial error")

		al.Close()
		sal.Close()
		el.Close()

		for _, p := range []string{accPath, succPath, failPath, errPath} {
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove %s: %v", p, err)
			}
		}

		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					al.Log(AccessRecord{Request: "GET /late HTTP/1.1", Status: 200, Time: now})
					sal.Log(AccessRecord{Request: "GET /late-ok HTTP/1.1", Status: 200, Time: now})
					sal.Log(AccessRecord{Request: "GET /late-err HTTP/1.1", Status: 500, Time: now})
					el.Logf(LevelError, "late worker=%d iter=%d", id, i)
					if i%5 == 0 {
						_ = al.Reopen()
						_ = sal.Reopen()
						_ = el.Reopen()
						al.Close()
						sal.Close()
						el.Close()
					}
				}
			}(g)
		}
		wg.Wait()

		for _, p := range []string{accPath, succPath, failPath, errPath} {
			if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
				t.Fatalf("closed logger reopened %s on late write (stat err = %v)", p, statErr)
			}
		}
	})

	t.Run("stream_and_custom_writer", func(t *testing.T) {
		alOut, err := OpenAccess("stdout", "$request $status")
		if err != nil {
			t.Fatal(err)
		}
		alErr, err := OpenAccess("stderr", "$request $status")
		if err != nil {
			t.Fatal(err)
		}
		sal, err := OpenSplit("stdout", "stderr", "$request $status")
		if err != nil {
			t.Fatal(err)
		}
		elErr, err := OpenError("stderr", LevelInfo)
		if err != nil {
			t.Fatal(err)
		}
		elOut, err := OpenError("stdout", LevelInfo)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		elBuf := OpenErrorWriter(&buf, LevelInfo)

		alOut.Close()
		alErr.Close()
		sal.Close()
		elErr.Close()
		elOut.Close()
		elBuf.Close()

		now := time.Now()
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					rec := AccessRecord{Request: "GET /std HTTP/1.1", Status: 200 + (i%2)*300, Time: now}
					alOut.Log(rec)
					alErr.Log(rec)
					sal.Log(rec)
					elErr.Logf(LevelWarn, "std err %d %d", id, i)
					elOut.Logf(LevelWarn, "std out %d %d", id, i)
					elBuf.Logf(LevelWarn, "buf %d %d", id, i)
				}
			}(g)
		}
		wg.Wait()

		if buf.Len() != 0 {
			t.Fatalf("closed custom-writer ErrorLog still wrote: %q", buf.String())
		}
	})
}

func TestRotatingFileRenameFailureBackoff(t *testing.T) {
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local)

	plantRenameBlocker := func(t *testing.T, dir string, ts time.Time) string {
		t.Helper()
		blocker := filepath.Join(dir, fmt.Sprintf("access-%s.log", ts.Format(backupTimeLayout)))
		if err := os.MkdirAll(blocker, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blocker, "pin"), []byte("lock"), 0644); err != nil {
			t.Fatal(err)
		}
		return blocker
	}

	t.Run("cooldown_suppresses_thrash_and_recovers", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		cur := base

		rf, err := OpenRotatingFile(path, RotateOptions{MaxSize: 10, MaxBackups: 3})
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		rf.now = func() time.Time { return cur }

		if _, err := rf.Write([]byte("line-0000\n")); err != nil {
			t.Fatal(err)
		}

		// Force os.Rename(r.path, backup) to fail across all OSes via a non-empty directory.
		blocker := plantRenameBlocker(t, dir, cur)
		if _, err := rf.Write([]byte("line-0001\n")); err != nil {
			t.Fatalf("Write should keep logging when rename fails: %v", err)
		}
		if bs := listRotatedBackups(t, dir, "access", ".log"); len(bs) != 0 {
			t.Fatalf("unexpected backup on failed rename: %v", bs)
		}

		// Remove the obstacle immediately, but stay within the 1s cooldown window:
		// writes must NOT attempt rotation yet.
		if err := os.RemoveAll(blocker); err != nil {
			t.Fatal(err)
		}
		cur = base.Add(200 * time.Millisecond)
		if _, err := rf.Write([]byte("line-0002\n")); err != nil {
			t.Fatal(err)
		}
		cur = base.Add(999 * time.Millisecond)
		if _, err := rf.Write([]byte("line-0003\n")); err != nil {
			t.Fatal(err)
		}
		if bs := listRotatedBackups(t, dir, "access", ".log"); len(bs) != 0 {
			t.Fatalf("rotation attempted before retryAfter cooldown elapsed: %v", bs)
		}
		active, err := os.ReadFile(path)
		wantAccum := "line-0000\nline-0001\nline-0002\nline-0003\n"
		if err != nil || string(active) != wantAccum {
			t.Fatalf("active during cooldown = %q (err=%v), want %q", string(active), err, wantAccum)
		}

		// Once 1s has elapsed, the next oversize write rotates all accumulated lines.
		cur = base.Add(time.Second)
		if _, err := rf.Write([]byte("line-0004\n")); err != nil {
			t.Fatal(err)
		}
		bs := listRotatedBackups(t, dir, "access", ".log")
		if len(bs) != 1 {
			t.Fatalf("backups after cooldown = %v, want 1", bs)
		}
		bakData, err := os.ReadFile(filepath.Join(dir, bs[0]))
		if err != nil || string(bakData) != wantAccum {
			t.Fatalf("rotated backup = %q (err=%v), want %q", string(bakData), err, wantAccum)
		}
		activeAfter, err := os.ReadFile(path)
		if err != nil || string(activeAfter) != "line-0004\n" {
			t.Fatalf("active after recovery = %q (err=%v), want %q", string(activeAfter), err, "line-0004\n")
		}
	})

	t.Run("reopen_and_setoptions_reset_cooldown", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		cur := base

		rf, err := OpenRotatingFile(path, RotateOptions{MaxSize: 10, MaxBackups: 3})
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		rf.now = func() time.Time { return cur }

		if _, err := rf.Write([]byte("seed-0001\n")); err != nil {
			t.Fatal(err)
		}
		blocker := plantRenameBlocker(t, dir, cur)
		if _, err := rf.Write([]byte("seed-0002\n")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(blocker); err != nil {
			t.Fatal(err)
		}

		// Still within 1s cooldown, SetOptions must reset retryAfter immediately.
		cur = base.Add(100 * time.Millisecond)
		rf.SetOptions(RotateOptions{MaxSize: 10, MaxBackups: 3})
		if _, err := rf.Write([]byte("after-opt\n")); err != nil {
			t.Fatal(err)
		}
		if bs := listRotatedBackups(t, dir, "access", ".log"); len(bs) != 1 {
			t.Fatalf("expected immediate rotation after SetOptions, got %v", bs)
		}

		// Trigger a second backoff and verify Reopen also resets retryAfter.
		cur = base.Add(2 * time.Second)
		blocker2 := plantRenameBlocker(t, dir, cur)
		if _, err := rf.Write([]byte("seed-0003\n")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(blocker2); err != nil {
			t.Fatal(err)
		}
		cur = cur.Add(100 * time.Millisecond)
		if err := rf.Reopen(); err != nil {
			t.Fatal(err)
		}
		if _, err := rf.Write([]byte("after-rop\n")); err != nil {
			t.Fatal(err)
		}
		if bs := listRotatedBackups(t, dir, "access", ".log"); len(bs) != 2 {
			t.Fatalf("expected immediate rotation after Reopen, got %v", bs)
		}
	})
}
