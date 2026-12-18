// release --force's three branches and the plain release's degraded
// verdict (P1-8 §3.3): force resolves the CURRENT holder through status
// and uses that holder's local token; a session-bound lease with no
// local token can only expire; a stale local token is cleared, never
// kept around.
package cli

import (
	"strings"
	"testing"
)

func TestRunReleaseForceClearsStaleTokenOnNotOwner(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("aws-sso-auth", "stale"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(map[string]any) (*toolReply, error) {
			return jsonReply(`{"held":true,"holder":"aws-sso-auth","purpose":"","acquired_at":"","expires_in_s":30,"owner_is_caller":false}`)
		},
		"input_lease_release": func(args map[string]any) (*toolReply, error) {
			if args["lease_id"] != "stale" {
				t.Errorf("release args = %v; want the current holder's local token", args)
			}
			return notOwnerReply()
		},
	}}
	stubSession(t, fs)
	var out, errOut strings.Builder
	if code := Run([]string{"release", "--force"}, &out, &errOut); code != ExitErr {
		t.Fatalf("force release with a stale token = exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "Error [LEASE_NOT_OWNER]") {
		t.Errorf("stderr = %q, want the server's text", errOut.String())
	}
	if _, ok, _ := loadLeaseToken("aws-sso-auth"); ok {
		t.Error("a token the server just rejected was kept; it can never authorize anything again")
	}
}

// TestRunReleaseForceInvalidHolderName: a holder registered over MCP
// with a name outside [A-Za-z0-9_-] cannot have a token file; say so
// (with the remaining lifetime) instead of touching the filesystem.
func TestRunReleaseForceInvalidHolderName(t *testing.T) {
	withTempHome(t)
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(map[string]any) (*toolReply, error) {
			return jsonReply(`{"held":true,"holder":"../escape/artist","purpose":"","acquired_at":"","expires_in_s":44,"owner_is_caller":false}`)
		},
		"input_lease_release": func(map[string]any) (*toolReply, error) {
			t.Error("release attempted for a holder that cannot have a token file")
			return notOwnerReply()
		},
	}}
	stubSession(t, fs)
	var out, errOut strings.Builder
	if code := Run([]string{"release", "--force"}, &out, &errOut); code != ExitErr {
		t.Fatalf("force release of an invalid holder name = exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "44 秒后过期") {
		t.Errorf("stderr = %q, want the remaining lifetime spelled out", errOut.String())
	}
}

// TestRunReleaseForceJSON: --json prints the tool's raw single-line JSON
// on both success paths (released, nothing held).
func TestRunReleaseForceJSON(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("h", "tok"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(map[string]any) (*toolReply, error) {
			return jsonReply(`{"held":true,"holder":"h","purpose":"p","acquired_at":"2026-12-18T12:00:00Z","expires_in_s":30,"owner_is_caller":false}`)
		},
		"input_lease_release": func(map[string]any) (*toolReply, error) {
			return jsonReply(`{"released":true}`)
		},
	}}
	stubSession(t, fs)
	var out, errOut strings.Builder
	if code := Run([]string{"release", "--force", "--json"}, &out, &errOut); code != ExitOK {
		t.Fatalf("force release --json = exit %d, stderr %q", code, errOut.String())
	}
	if got := strings.TrimSpace(out.String()); got != `{"released":true}` {
		t.Errorf("stdout = %q, want the raw release JSON", got)
	}

	fs.replies["input_lease_status"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}`)
	}
	out.Reset()
	if code := Run([]string{"release", "--force", "--json"}, &out, &errOut); code != ExitOK {
		t.Fatalf("force release --json with nothing held = exit %d", code)
	}
	if !strings.HasPrefix(strings.TrimSpace(out.String()), `{"held":false`) {
		t.Errorf("stdout = %q, want the raw status JSON", out.String())
	}
}

// TestRunReleaseWithoutTokenProbesTheLeaseSystem: with no local token
// the CLI cannot even call input_lease_release, so the degradation
// verdict comes from a status probe — an old binary makes that a
// success (nothing to release), a working server makes it the local
// error it is.
func TestRunReleaseWithoutTokenProbesTheLeaseSystem(t *testing.T) {
	withTempHome(t)

	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(args map[string]any) (*toolReply, error) {
			return nil, oldBinaryError("input_lease_status")
		},
	}}
	stubSession(t, fs)
	var out, errOut strings.Builder
	if code := Run([]string{"release", "--holder", "nobody"}, &out, &errOut); code != ExitOK {
		t.Fatalf("release without a token against an old binary = exit %d, want 0; stderr %q", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("stderr = %q, want the WARN line", errOut.String())
	}

	fs.replies["input_lease_status"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}`)
	}
	errOut.Reset()
	if code := Run([]string{"release", "--holder", "nobody"}, &out, &errOut); code != ExitErr {
		t.Fatalf("release without a token against a working server = exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), `no saved token for holder "nobody"`) {
		t.Errorf("stderr = %q", errOut.String())
	}
	if strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("a working server must not print the WARN: %q", errOut.String())
	}
}

// TestRunReleaseForceNeedsNoHolderFlag: --force ignores --holder; the
// holder comes from the server.
func TestRunReleaseForceNeedsNoHolderFlag(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("other", "tok-other"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(map[string]any) (*toolReply, error) {
			return jsonReply(`{"held":true,"holder":"other","purpose":"","acquired_at":"","expires_in_s":30,"owner_is_caller":false}`)
		},
		"input_lease_release": func(args map[string]any) (*toolReply, error) {
			if args["lease_id"] != "tok-other" {
				t.Errorf("release args = %v", args)
			}
			return jsonReply(`{"released":true}`)
		},
	}}
	stubSession(t, fs)
	var out, errOut strings.Builder
	if code := Run([]string{"release", "--force", "--holder", "ignored"}, &out, &errOut); code != ExitOK {
		t.Fatalf("force release = exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "released holder other via its local token") {
		t.Errorf("stdout = %q", out.String())
	}
}
