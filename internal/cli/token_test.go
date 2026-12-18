// Token file behavior (P1-8 §H): location, content, permissions, idempotent
// removal. Every test runs with HOME pointed at a temporary directory so
// nothing ever touches the developer's real ~/.hermes-browser.
package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withTempHome points HOME at a fresh temp dir for the test's duration.
// Every HB_* override is cleared as well: they apply on top of whatever
// config file config.LoadFrom reads, so an exported HB_SERVER_HTTP_BIND or
// HB_TOKEN in the developer's shell would silently send the real-server
// tests' CLI calls — acquire, release --force — to THAT server instead of
// the in-process one. (An empty value is "not set" for every override.)
func withTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HERMES_BROWSER_CONFIG", "") // keep the env from leaking a config in
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "HB_") {
			t.Setenv(name, "")
		}
	}
	return home
}

func TestSaveLeaseTokenCreatesDirAndFileWithPermissions(t *testing.T) {
	home := withTempHome(t)
	path, err := saveLeaseToken("aws-sso-auth", "deadbeef")
	if err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	if want := filepath.Join(home, ".hermes-browser", "lease", "aws-sso-auth.token"); path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading token file: %v", err)
	}
	if string(data) != "deadbeef" {
		t.Fatalf("token file content = %q, want %q", data, "deadbeef")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file permissions = %o, want 600", perm)
	}
	dirFi, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := dirFi.Mode().Perm(); perm != 0o700 {
		t.Errorf("lease dir permissions = %o, want 700", perm)
	}
}

func TestSaveLeaseTokenOverwrites(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("h", "first"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	if _, err := saveLeaseToken("h", "second"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	got, ok, err := loadLeaseToken("h")
	if err != nil || !ok {
		t.Fatalf("loadLeaseToken = %q, %v, %v", got, ok, err)
	}
	if got != "second" {
		t.Fatalf("token = %q, want second", got)
	}
}

func TestLoadLeaseTokenMissing(t *testing.T) {
	withTempHome(t)
	got, ok, err := loadLeaseToken("nobody")
	if err != nil {
		t.Fatalf("loadLeaseToken: %v", err)
	}
	if ok || got != "" {
		t.Fatalf("loadLeaseToken = %q, %v; want \"\", false", got, ok)
	}
}

func TestLoadLeaseTokenToleratesTrailingNewline(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("h", "abc"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	path, _ := leaseTokenPath("h")
	if err := os.WriteFile(path, []byte("abc\n"), 0o600); err != nil {
		t.Fatalf("rewriting with newline: %v", err)
	}
	got, ok, err := loadLeaseToken("h")
	if err != nil || !ok || got != "abc" {
		t.Fatalf("loadLeaseToken = %q, %v, %v; want abc", got, ok, err)
	}
}

func TestRemoveLeaseTokenIdempotent(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("h", "abc"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	if err := removeLeaseToken("h"); err != nil {
		t.Fatalf("removeLeaseToken: %v", err)
	}
	if err := removeLeaseToken("h"); err != nil {
		t.Fatalf("second removeLeaseToken: %v", err)
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Fatal("token still present after removal")
	}
}

// TestSaveLeaseTokenTightensExistingPermissions: 0600/0700 are
// enforced, not merely requested at creation. A directory or file that
// predates the write with wider bits — an older umask, a manual chmod —
// ends up with the documented permissions.
func TestSaveLeaseTokenTightensExistingPermissions(t *testing.T) {
	home := withTempHome(t)
	dir := filepath.Join(home, ".hermes-browser", "lease")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "h.token")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Explicit, so the setup does not depend on the umask.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod file: %v", err)
	}

	if _, err := saveLeaseToken("h", "new"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("token file permissions after save = %v, %v; want 600", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("lease dir permissions after save = %v, %v; want 700", fi.Mode().Perm(), err)
	}
	if got, ok, _ := loadLeaseToken("h"); !ok || got != "new" {
		t.Errorf("token = %q, %v; want new", got, ok)
	}
}

// TestSaveLeaseTokenLeavesNoTemporaryFiles: the write lands through a
// temporary file and a rename; nothing but the token may remain.
func TestSaveLeaseTokenLeavesNoTemporaryFiles(t *testing.T) {
	home := withTempHome(t)
	if _, err := saveLeaseToken("h", "first"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	if _, err := saveLeaseToken("h", "second"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".hermes-browser", "lease"))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "h.token" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("lease dir = %q; want only h.token", names)
	}
}
