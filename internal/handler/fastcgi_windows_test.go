package handler

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// Exercise the FilePath guard on Windows before os.Stat or os.Open has
// a chance to resolve an alternative name for the script.
func TestFastCGIWindowsScriptFilePath(t *testing.T) {
	root := t.TempDir()
	for prefix, st := range map[string]*Static{
		"/":     {Root: root, Prefix: "/"},
		"/app/": {Alias: root, Prefix: "/app/"},
	} {
		if got := st.FilePath(prefix + "index.php"); got != filepath.Join(root, "index.php") {
			t.Fatalf("ordinary script under %q mapped to %q", prefix, got)
		}
		for _, name := range []string{"index.php.", "index.php%20", "index.php::$DATA", "sub%5C..%5Cindex.php%2E"} {
			r := httptest.NewRequest("GET", prefix+name, nil)
			if got := st.FilePath(r.URL.Path); got != "" {
				t.Errorf("%s mapped to %q, want no filesystem path", r.RequestURI, got)
			}
		}
	}
}
