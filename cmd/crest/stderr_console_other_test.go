//go:build !windows

package main

import (
	"fmt"
	"strings"
	"testing"
)

// Windows 上普通文件句柄会阻止改名，以下场景需要在 stderr 一直打开时轮转。
func TestConsoleLogRotationWithRedirectedStderr(t *testing.T) {
	p, siteAddr := startRedirectedConsole(t)

	// 写到轮转发生为止，之后的日志只进新的 console.log。
	for i := 0; len(p.consoleBackups()) == 0; i++ {
		if i == 100 {
			t.Fatalf("console.log never rotated:\n%s", p.read(p.console))
		}
		triggerProxyError(t, siteAddr, fmt.Sprintf("fill-%d", i))
	}
	rotated := p.consoleBackups()
	if len(rotated) != 1 {
		t.Fatalf("backups after the first rotation: %v", rotated)
	}
	frozen := p.read(rotated[0])
	if !strings.Contains(frozen, "/ui?token=") || strings.Contains(p.read(p.console), "/ui?token=") {
		t.Fatalf("rotation did not move the startup lines to the backup:\n%s", frozen)
	}
	p.signal("reload", "reloaded")
	triggerProxyError(t, siteAddr, "after-rotation")
	p.wantConsoleOnce("after rotation", "crest: configuration reloaded\n")
	p.wantConsoleOnce("after rotation", "[error] proxy error for GET /after-rotation: ")
	p.stop()
	p.wantConsoleOnce("after stop", "stop requested via control channel")

	if b := p.consoleBackups(); len(b) != 1 || b[0] != rotated[0] {
		t.Fatalf("backups = %v, want only %v", b, rotated)
	}
	if now := p.read(rotated[0]); now != frozen {
		t.Fatalf("the rotated backup kept growing: %d -> %d bytes\nadded: %q", len(frozen), len(now), strings.TrimPrefix(now, frozen))
	}
}
