// Unit tests for the lease CLI's argument handling (P1-8 §H): the
// SplitLeaseArgs dispatch rules, the flag parsing, the holder validation,
// the exit-code contract and the /mcp URL derivation.
package cli

import (
	"bytes"
	"io"
	"testing"
)

func TestSplitLeaseArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string // nil means ok=false
	}{
		{name: "bare subcommand", args: []string{"lease", "status"}, want: []string{"status"}},
		{name: "lease word only", args: []string{"lease"}, want: []string{}},
		{name: "lease with flags after", args: []string{"lease", "-c", "x.yaml", "status"}, want: []string{"-c", "x.yaml", "status"}},
		{name: "separated -c before lease", args: []string{"-c", "x.yaml", "lease", "status"}, want: []string{"-c", "x.yaml", "status"}},
		{name: "attached -c= before lease", args: []string{"-c=x.yaml", "lease", "acquire"}, want: []string{"-c=x.yaml", "acquire"}},
		{name: "separated --config before lease", args: []string{"--config", "x.yaml", "lease", "status"}, want: []string{"--config", "x.yaml", "status"}},
		{name: "attached --config= before lease", args: []string{"--config=x.yaml", "lease", "status"}, want: []string{"--config=x.yaml", "status"}},
		{name: "no arguments", args: nil, want: nil},
		{name: "server invocation without -c", args: []string{"--help"}, want: nil},
		{name: "config only", args: []string{"-c", "x.yaml"}, want: nil},
		{name: "config only, attached", args: []string{"-c=x.yaml"}, want: nil},
		{name: "lease as -c value, not subcommand", args: []string{"-c", "lease", "status"}, want: nil},
		{name: "lease as --config value", args: []string{"--config", "lease"}, want: nil},
		{name: "other positional first", args: []string{"serve", "lease"}, want: nil},
		{name: "other flag first", args: []string{"--json", "lease"}, want: nil},
		{name: "dash dash hides lease", args: []string{"--", "lease", "status"}, want: nil},
		{name: "dangling -c", args: []string{"-c"}, want: nil},
		{name: "server-like unknown flag", args: []string{"-v"}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rest, ok := SplitLeaseArgs(tc.args)
			if tc.want == nil {
				if ok {
					t.Fatalf("SplitLeaseArgs(%q) = ok, want not ok", tc.args)
				}
				return
			}
			if !ok {
				t.Fatalf("SplitLeaseArgs(%q) = not ok, want %q", tc.args, tc.want)
			}
			if len(rest) != len(tc.want) {
				t.Fatalf("SplitLeaseArgs(%q) = %q, want %q", tc.args, rest, tc.want)
			}
			for i := range rest {
				if rest[i] != tc.want[i] {
					t.Fatalf("SplitLeaseArgs(%q) = %q, want %q", tc.args, rest, tc.want)
				}
			}
		})
	}
}

func TestParseLeaseFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want leaseFlags
	}{
		{
			name: "flags before and after the subcommand",
			args: []string{"--json", "status", "--holder", "aws-sso-auth"},
			want: leaseFlags{sub: "status", holder: "aws-sso-auth", jsonOut: true},
		},
		{
			name: "global -c in front",
			args: []string{"-c", "/etc/x.yaml", "acquire", "--holder", "h1", "--purpose", "p", "--ttl", "300", "--wait", "5"},
			want: leaseFlags{config: "/etc/x.yaml", sub: "acquire", holder: "h1", purpose: "p", ttl: 300, wait: 5},
		},
		{
			name: "attached config spelling",
			args: []string{"--config=/etc/y.yaml", "release", "--force"},
			want: leaseFlags{config: "/etc/y.yaml", sub: "release", force: true},
		},
		{
			name: "adopt",
			args: []string{"adopt", "--holder", "gemini-brainstorm", "--lease-id", "abc123"},
			want: leaseFlags{sub: "adopt", holder: "gemini-brainstorm", leaseID: "abc123"},
		},
		{
			name: "exec with dash dash command containing -c",
			args: []string{"exec", "--holder", "h", "--ttl", "600", "--", "sh", "-c", "echo hi"},
			want: leaseFlags{sub: "exec", holder: "h", ttl: 600, cmd: []string{"sh", "-c", "echo hi"}},
		},
		{
			name: "exec without dash dash",
			args: []string{"exec", "--holder", "h", "xdotool", "type", "hello"},
			want: leaseFlags{sub: "exec", holder: "h", cmd: []string{"xdotool", "type", "hello"}},
		},
		{
			name: "alias flag config",
			args: []string{"status", "--config", "z.yaml"},
			want: leaseFlags{config: "z.yaml", sub: "status"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lf, err := parseLeaseFlags(io.Discard, tc.args)
			if err != nil {
				t.Fatalf("parseLeaseFlags(%q) returned %v", tc.args, err)
			}
			if lf.config != tc.want.config || lf.sub != tc.want.sub || lf.holder != tc.want.holder ||
				lf.purpose != tc.want.purpose || lf.ttl != tc.want.ttl || lf.wait != tc.want.wait ||
				lf.leaseID != tc.want.leaseID || lf.force != tc.want.force || lf.jsonOut != tc.want.jsonOut {
				t.Fatalf("parseLeaseFlags(%q) = %+v, want %+v", tc.args, *lf, tc.want)
			}
			if len(lf.cmd) != len(tc.want.cmd) {
				t.Fatalf("cmd = %q, want %q", lf.cmd, tc.want.cmd)
			}
			for i := range lf.cmd {
				if lf.cmd[i] != tc.want.cmd[i] {
					t.Fatalf("cmd = %q, want %q", lf.cmd, tc.want.cmd)
				}
			}
		})
	}
}

func TestParseLeaseFlagsHelp(t *testing.T) {
	// --help/-h (and a bare `lease`) report help through lf.help; the
	// flag package stays silent and Run prints the usage exactly once, on
	// stdout (TestRunHelpExitsZero pins that).
	for _, args := range [][]string{
		{"--help"}, {"-h"}, {}, {"status", "--help"}, {"exec", "-h"},
	} {
		var out bytes.Buffer
		lf, err := parseLeaseFlags(&out, args)
		if err != nil {
			t.Fatalf("parseLeaseFlags(%q) returned %v", args, err)
		}
		if !lf.help {
			t.Fatalf("parseLeaseFlags(%q) did not report help", args)
		}
		if out.Len() != 0 {
			t.Fatalf("parseLeaseFlags(%q) printed on its own: %q", args, out.String())
		}
	}
}

func TestParseLeaseFlagsRejectsUnknownFlags(t *testing.T) {
	var errOut bytes.Buffer
	if _, err := parseLeaseFlags(&errOut, []string{"status", "--nope"}); err == nil {
		t.Fatal("unknown flag accepted")
	}
	if !bytes.Contains(errOut.Bytes(), []byte("-nope")) {
		t.Fatalf("error output does not name the flag: %q", errOut.String())
	}
}

func TestCheckUsage(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(lf *leaseFlags)
		wantErr string // empty means valid
	}{
		{name: "valid status", mutate: func(l *leaseFlags) { l.sub = "status" }},
		{name: "unknown subcommand", mutate: func(l *leaseFlags) { l.sub = "restart" }, wantErr: "unknown subcommand"},
		{name: "valid acquire", mutate: func(l *leaseFlags) { l.sub = "acquire"; l.holder = "aws-sso-auth" }},
		{name: "acquire without holder", mutate: func(l *leaseFlags) { l.sub = "acquire" }, wantErr: "--holder is required"},
		{name: "exec without command", mutate: func(l *leaseFlags) { l.sub = "exec"; l.holder = "h" }, wantErr: "exec needs a command"},
		{name: "adopt without lease-id", mutate: func(l *leaseFlags) { l.sub = "adopt"; l.holder = "h" }, wantErr: "--lease-id is required"},
		{name: "negative ttl", mutate: func(l *leaseFlags) { l.sub = "status"; l.ttl = -1 }, wantErr: "--ttl"},
		{name: "holder with slash", mutate: func(l *leaseFlags) { l.sub = "acquire"; l.holder = "../evil" }, wantErr: "--holder"},
		{name: "holder with space", mutate: func(l *leaseFlags) { l.sub = "acquire"; l.holder = "bad name" }, wantErr: "--holder"},
		{name: "holder with dot", mutate: func(l *leaseFlags) { l.sub = "acquire"; l.holder = "a.b" }, wantErr: "--holder"},
		{name: "holder charset edges ok", mutate: func(l *leaseFlags) { l.sub = "acquire"; l.holder = "A-z_09-_" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lf := &leaseFlags{}
			tc.mutate(lf)
			err := lf.checkUsage()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkUsage returned %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkUsage returned nil, want error containing %q", tc.wantErr)
			}
			if !bytes.Contains([]byte(err.Error()), []byte(tc.wantErr)) {
				t.Fatalf("checkUsage = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidHolder(t *testing.T) {
	for _, s := range []string{"a", "aws-sso-auth", "gemini_brainstorm", "X_9-", "_", "-"} {
		if !validHolder(s) {
			t.Errorf("validHolder(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "a b", "a/b", "..", "a.b", "键", "a	b", "a\nb", "a:b"} {
		if validHolder(s) {
			t.Errorf("validHolder(%q) = true, want false", s)
		}
	}
}

func TestExitCodeConstants(t *testing.T) {
	if ExitOK != 0 || ExitErr != 1 || ExitLeaseHeld != 75 {
		t.Fatalf("exit codes = %d/%d/%d, want 0/1/75", ExitOK, ExitErr, ExitLeaseHeld)
	}
}

func TestMCPURL(t *testing.T) {
	cases := []struct {
		bind string
		want string
	}{
		{bind: "0.0.0.0:19875", want: "http://127.0.0.1:19875/mcp"},
		{bind: ":19875", want: "http://127.0.0.1:19875/mcp"},
		{bind: "[::]:19875", want: "http://127.0.0.1:19875/mcp"},
		{bind: "127.0.0.1:19875", want: "http://127.0.0.1:19875/mcp"},
		{bind: "192.168.1.5:19875", want: "http://192.168.1.5:19875/mcp"},
	}
	for _, tc := range cases {
		got, err := mcpURL(tc.bind)
		if err != nil {
			t.Fatalf("mcpURL(%q) returned %v", tc.bind, err)
		}
		if got != tc.want {
			t.Errorf("mcpURL(%q) = %q, want %q", tc.bind, got, tc.want)
		}
	}
	for _, bind := range []string{"", "no-port", ":notaport", ":::19875"} {
		_, err := mcpURL(bind)
		if err == nil {
			t.Errorf("mcpURL(%q) = nil error, want an error", bind)
		}
	}
	if _, err := mcpURL(""); err == nil || err.Error() != "HTTP bind not configured" {
		t.Errorf("mcpURL(\"\") = %v, want %q", err, "HTTP bind not configured")
	}
}
