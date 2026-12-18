// Token file behavior (P1-8 §H): location, content, permissions, idempotent
// removal. Every test runs with HOME pointed at a temporary directory so
// nothing ever touches the developer's real ~/.hermes-browser.
package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// withTempHome points HOME at a fresh temp dir for the test's duration.
func withTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HERMES_BROWSER_CONFIG", "") // keep the env from leaking a config in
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
