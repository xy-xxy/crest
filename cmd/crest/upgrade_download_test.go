package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseChecksumExactAsset(t *testing.T) {
	const name = "crest-linux-arm64"
	sum, other := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	var similar string
	for _, file := range []string{name + ".tar.gz", "my-" + name, name + "-debug"} {
		similar += other + "  " + file + "\n"
	}
	if got, err := parseChecksum([]byte(similar), name); err == nil {
		t.Errorf("matched another asset's digest %q", got)
	}
	// Text and binary mode entries may agree even when their hex case differs.
	binary := strings.ToUpper(sum) + " *" + name + "\r\n"
	for _, sums := range []string{similar + binary, binary + sum + "  " + name + "\n" + similar} {
		if got, err := parseChecksum([]byte(sums), name); err != nil || got != sum {
			t.Errorf("digest = %q, %v, want %q", got, err, sum)
		}
	}
}

func TestUpgradeRequiresExactChecksumEntry(t *testing.T) {
	sum := fmt.Sprintf("%x", sha256.Sum256(stubBinary(t)))
	name, _ := releaseAssetName(hostPlatform())
	for _, tc := range []struct {
		name, manifest, wantErr string
	}{
		// After the space and the text-mode marker, every byte is filename data.
		{"literal asterisk", sum + "  *" + name + "\n", "no entry"},
		{"leading space", sum + "   " + name + "\n", "no entry"},
		{"trailing space", sum + "  " + name + " \n", "no entry"},
		{"conflicting binary entry", sum + "  " + name + "\n" + strings.Repeat("0", 64) + " *" + name + "\n", "conflicting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixture(t, hostPlatform())
			f.service.state = serviceState{Running: true, Executable: f.exe}
			g := f.github
			g.sums = tc.manifest
			err := f.upgrade()
			if g.downloadedBinary() {
				t.Errorf("downloaded binary for manifest %q, files = %v, service calls = %v", g.sums, f.files(), f.service.calls)
			}
			f.assertUntouched(err, tc.wantErr)
		})
	}
}

// Serve the release and its assets through a local TLS endpoint. Keep the
// upgrader's redirect policy, trusting only the test server's certificate.
func (f *upgradeFixture) serveTLS(handler http.HandlerFunc) {
	srv := httptest.NewTLSServer(handler)
	f.t.Cleanup(srv.Close)
	f.github.url, f.apiBase = srv.URL, srv.URL
	f.client.Transport = srv.Client().Transport
}

func TestUpgradeDownloadDowngrade(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("sent HTTP request to %s", r.URL)
	}))
	defer plain.Close()
	for _, path := range []string{"/dl/sums", "/storage/binary"} {
		t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
			f := newUpgradeFixture(t, hostPlatform())
			f.service.state.Running = true
			f.serveTLS(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					http.Redirect(w, r, plain.URL+path, http.StatusFound)
					return
				}
				f.github.ServeHTTP(w, r)
			})
			f.assertUntouched(f.upgrade(), "refusing a redirect from HTTPS to http")
			if got := f.github.downloadedBinary(); got != (path == "/storage/binary") {
				t.Errorf("downgrade at %s, binary requested = %v", path, got)
			}
		})
	}
}

func TestUpgradeDocumentLimits(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		releaseSize, sumsSize int
		wantErr               string
	}{
		{"exact limits", maxReleaseJSONBytes, maxChecksumBytes, ""},
		{"release one byte over", maxReleaseJSONBytes + 1, maxChecksumBytes, "query release"},
		{"checksums one byte over", maxReleaseJSONBytes, maxChecksumBytes + 1, "download SHA256SUMS.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixture(t, hostPlatform())
			f.service.state.Running = true
			// Both documents are valid even at the shorter length. Silently
			// truncating the response to the cap would install the binary.
			g := f.github
			g.sums += strings.Repeat("\n", tc.sumsSize-len(g.sums))
			f.serveTLS(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/releases/latest") {
					rec := httptest.NewRecorder()
					g.ServeHTTP(rec, r)
					io.WriteString(w, rec.Body.String()+strings.Repeat(" ", tc.releaseSize-rec.Body.Len()))
					return
				}
				g.ServeHTTP(w, r)
			})
			err := f.upgrade()
			if tc.wantErr == "" {
				f.assertUpgraded(err)
				return
			}
			f.assertUntouched(err, tc.wantErr)
			if !strings.Contains(err.Error(), "exceeds") || g.downloadedBinary() {
				t.Fatalf("expected rejection before binary download, got %v, requests = %v", err, g.requests)
			}
		})
	}
}

func TestUpgradeRejectsTruncatedChecksumAsset(t *testing.T) {
	f := newUpgradeFixture(t, hostPlatform())
	f.service.state.Running = true
	// The release lists the complete manifest, but the server returns just
	// the valid prefix, with a matching HTTP Content-Length for that prefix.
	prefix := f.github.sums
	f.github.sums += strings.Repeat("0", 64) + "  " + f.github.assetName + "\n"
	f.serveTLS(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dl/sums" {
			io.WriteString(w, prefix)
			return
		}
		f.github.ServeHTTP(w, r)
	})
	err := f.upgrade()
	if f.github.downloadedBinary() {
		t.Errorf("downloaded binary after receiving %d of %d manifest bytes, files = %v, service calls = %v",
			len(prefix), len(f.github.sums), f.files(), f.service.calls)
	}
	f.assertUntouched(err, "SHA256SUMS.txt")
}

func TestUpgradeChecksumAssetSize(t *testing.T) {
	requested := func(g *fakeGitHub, path string) bool {
		for _, p := range g.requests {
			if p == path {
				return true
			}
		}
		return false
	}
	t.Run("longer than listed", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.serveTLS(func(w http.ResponseWriter, r *http.Request) {
			f.github.ServeHTTP(w, r)
			if r.URL.Path == "/dl/sums" {
				io.WriteString(w, "\n")
			}
		})
		f.assertUntouched(f.upgrade(), "but the release lists")
		if f.github.downloadedBinary() {
			t.Error("downloaded the binary")
		}
	})
	t.Run("listed over the limit", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.github.sums += strings.Repeat("\n", maxChecksumBytes)
		f.assertUntouched(f.upgrade(), "exceeds")
		if requested(f.github, "/dl/sums") {
			t.Error("requested a checksum file that is too large")
		}
	})
}

func TestUpgradeBinarySizeLimits(t *testing.T) {
	for _, delta := range []int64{-1, 1} {
		t.Run(fmt.Sprintf("valid digest but listed size %+d", delta), func(t *testing.T) {
			f := newUpgradeFixture(t, hostPlatform())
			f.service.state.Running = true
			f.github.size += delta
			f.assertUntouched(f.upgrade(), "size differs")
		})
	}
	for _, size := range []int64{-1, 0, maxBinaryBytes + 1} {
		t.Run(fmt.Sprintf("listed %d", size), func(t *testing.T) {
			f := newUpgradeFixture(t, hostPlatform())
			f.github.size = size
			f.assertUntouched(f.upgrade(), "unexpected size")
			if len(f.github.requests) != 1 {
				t.Errorf("requested assets for invalid size: %v", f.github.requests)
			}
		})
	}
	t.Run("stream one byte over", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.service.state.Running = true
		f.github.size = maxBinaryBytes
		f.serveTLS(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/storage/binary" {
				f.github.ServeHTTP(w, r)
				return
			}
			// Chunked response with no advertised HTTP length. Stream the
			// boundary case without allocating a 64 MiB fixture in memory.
			w.(http.Flusher).Flush()
			var block [32 << 10]byte
			for left := maxBinaryBytes + 1; left > 0; {
				n := len(block)
				if left < n {
					n = left
				}
				if _, err := w.Write(block[:n]); err != nil {
					return
				}
				left -= n
			}
		})
		f.assertUntouched(f.upgrade(), "size differs")
	})
}
