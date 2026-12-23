//go:build linux

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLinuxServiceInstallAndUninstall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crest.service")
	var calls [][]string
	m := &linuxServiceManager{unitPath: path, command: func(args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[0] == "show" {
			return []byte("LoadState=not-found\n"), nil
		}
		return nil, nil
	}}
	spec, err := makeServiceSpec("/opt/crest app/crest", "/etc/crest app/crest.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Install(spec); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"show-environment"}, {"show", "crest.service", "--property=LoadState"}, {"daemon-reload"}, {"enable", "crest.service"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("registration commands=%v", calls)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != systemdUnit(spec) {
		t.Fatalf("unit file=%q err=%v", b, err)
	}
	if err = m.Install(spec); err == nil {
		t.Fatal("existing service overwritten")
	}
	if err = m.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unit not removed: %v", err)
	}
	if !reflect.DeepEqual(calls[len(calls)-3:], [][]string{{"stop", "crest.service"}, {"disable", "crest.service"}, {"daemon-reload"}}) {
		t.Fatalf("uninstall commands=%v", calls)
	}
}
func TestLinuxServiceRegistrationFailureIsReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crest.service")
	m := &linuxServiceManager{unitPath: path, command: func(args ...string) ([]byte, error) {
		if args[0] == "show" {
			return []byte("LoadState=not-found\n"), nil
		}
		if args[0] == "enable" {
			return []byte("permission denied"), errors.New("failed")
		}
		return nil, nil
	}}
	spec, _ := makeServiceSpec("/opt/crest", "/etc/crest.yml")
	err := m.Install(spec)
	if err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("partial failure hidden: %v", err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("saved registration unavailable for repair")
	}
}
func TestSystemdReadinessNotification(t *testing.T) {
	// Unix socket path length is limited; avoid long test directory prefixes.
	d, err := os.MkdirTemp("/tmp", "crest-notify-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	socket := filepath.Join(d, "notify")
	ln, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err = notifySystemdReady(socket); err != nil {
		t.Fatal(err)
	}
	ln.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 128)
	n, _, err := ln.ReadFromUnix(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "READY=1") {
		t.Fatalf("notification=%q %v", buf[:n], err)
	}
}

func TestLinuxServiceDoesNotShadowVendorUnit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crest.service")
	m := &linuxServiceManager{unitPath: path, command: func(args ...string) ([]byte, error) {
		if args[0] == "show" {
			return []byte("LoadState=loaded\n"), nil
		}
		return nil, nil
	}}
	spec, _ := makeServiceSpec("/opt/crest", "/etc/crest.yml")
	if err := m.Install(spec); err == nil {
		t.Fatal("overrode a service installed outside /etc/systemd/system")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("created overriding unit")
	}
}

func TestLinuxServiceInspect(t *testing.T) {
	dir := t.TempDir()
	unit := filepath.Join(dir, "crest.service")
	spec, err := makeServiceSpec("/opt/crest app/crest", "/etc/crest app/crest.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(unit, []byte(systemdUnit(spec)), 0644); err != nil {
		t.Fatal(err)
	}
	manual := filepath.Join(dir, "custom.service")
	writeConf(t, manual, `[Service]
ExecStart=-@/opt/crest/crest crest run-service \
    -c=/opt/crest/crest.yml
ExecReload=/other -s reload -c /other.yml
`)
	for _, tc := range []struct {
		output  string
		err     error
		unit    string
		want    serviceState
		wantErr bool
	}{
		{"LoadState=loaded\nActiveState=active\n", nil, unit, serviceState{true, spec.Executable, "/etc/crest app/crest.yml"}, false},
		{"ActiveState=active\nLoadState=loaded\n", nil, manual, serviceState{true, "/opt/crest/crest", "/opt/crest/crest.yml"}, false},
		{"LoadState=loaded\nActiveState=inactive\n", nil, unit, serviceState{false, spec.Executable, "/etc/crest app/crest.yml"}, false},
		{"LoadState=loaded\nActiveState=activating\n", nil, unit, serviceState{false, spec.Executable, "/etc/crest app/crest.yml"}, false},
		{"LoadState=loaded\nActiveState=active\n", nil, filepath.Join(dir, "vendor"), serviceState{Running: true}, false},
		{"LoadState=not-found\nActiveState=inactive\n", nil, filepath.Join(dir, "none"), serviceState{}, false},
		// no systemd on this host
		{"", errors.New("exec: not found"), filepath.Join(dir, "none"), serviceState{}, false},
		{"Failed to connect to bus", errors.New("exit status 1"), unit, serviceState{false, spec.Executable, "/etc/crest app/crest.yml"}, true},
	} {
		m := &linuxServiceManager{unitPath: tc.unit, command: func(...string) ([]byte, error) { return []byte(tc.output), tc.err }}
		got, err := m.Inspect()
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%q: Inspect() = %+v, %v; want %+v", tc.output, got, err, tc.want)
		}
	}
}
