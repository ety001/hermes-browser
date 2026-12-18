package mcp

// What the model sees: the descriptions and the input schema of the four
// input_lease tools (docs/PLAN-INPUT-LEASE.md §3.3).

import (
	"reflect"
	"strings"
	"testing"
)

var inputLeaseToolNames = []string{"input_lease_acquire", "input_lease_release", "input_lease_renew", "input_lease_status"}

// TestInputLeaseToolSchema pins the advertised input schema of each
// input_lease tool to §3.3 — parameter names, JSON types, and which
// parameters are required — and that the registered tool carries its
// handler.
func TestInputLeaseToolSchema(t *testing.T) {
	cases := map[string]struct {
		props    map[string]string // parameter -> JSON type
		required []string
	}{
		"input_lease_acquire": {
			map[string]string{"holder": "string", "purpose": "string", "ttl_s": "number", "wait_s": "number"},
			[]string{"holder"},
		},
		"input_lease_renew": {
			map[string]string{"ttl_s": "number", "lease_id": "string"},
			nil,
		},
		"input_lease_release": {
			map[string]string{"lease_id": "string"},
			nil,
		},
		"input_lease_status": {
			map[string]string{"lease_id": "string"},
			nil,
		},
	}

	tools := newTestServer().MCPServer().ListTools()
	for _, name := range inputLeaseToolNames {
		tc := cases[name]
		t.Run(name, func(t *testing.T) {
			st, ok := tools[name]
			if !ok {
				t.Fatalf("tool %q is not registered", name)
			}
			if st.Handler == nil {
				t.Errorf("tool %q has no handler", name)
			}
			schema := st.Tool.InputSchema
			if schema.Type != "object" {
				t.Errorf("schema type = %q, want object", schema.Type)
			}
			got := map[string]string{}
			for param, prop := range schema.Properties {
				propSchema, ok := prop.(map[string]any)
				if !ok {
					t.Fatalf("parameter %q schema is %T, want an object", param, prop)
				}
				typ, _ := propSchema["type"].(string)
				if _, seen := propSchema["description"]; !seen {
					t.Errorf("parameter %q has no description", param)
				}
				got[param] = typ
			}
			if !reflect.DeepEqual(got, tc.props) {
				t.Errorf("parameters (name:type) = %v, want exactly %v", got, tc.props)
			}
			if got, want := sortedStrings(schema.Required), sortedStrings(tc.required); !equalStrings(got, want) {
				t.Errorf("Required = %v, want exactly %v", got, want)
			}
		})
	}
}

// TestInputLeaseToolDescriptions keeps the text the model reads honest.
// input_lease_acquire must say what the lease covers (the §2.3
// foreground-changing tools and OS-level input), that read-only and
// background tools are unaffected, that the lease must be released, the
// single-call wait cap and the client-side loop, and that lease_id must be
// kept. None of the four may promise an enforcement the server does not
// have yet: the mode switch (advisory / strict) is P2.
func TestInputLeaseToolDescriptions(t *testing.T) {
	tools := newTestServer().MCPServer().ListTools()
	for _, name := range inputLeaseToolNames {
		if _, ok := tools[name]; !ok {
			t.Fatalf("tool %q is not registered", name)
		}
	}

	acquire := tools["input_lease_acquire"].Tool.Description
	for _, want := range []string{
		"switch_tab", "new_tab", "navigate", "close_tab", // §2.3 foreground-changing tools
		"OS-level input", "xdotool", // outside the server
		"Read-only and background tools", "never need it", // read path unaffected
		"cooperative",                                  // no enforcement yet
		"MUST release", "input_lease_release", "ttl_s", // release duty, TTL fallback
		"max_wait_s", "30s by default", "loop the call yourself", // wait cap
		"LEASE_HELD", // what a blocked caller gets
		"lease_id",   // keep the token
	} {
		if !strings.Contains(acquire, want) {
			t.Errorf("input_lease_acquire description does not mention %q:\n%s", want, acquire)
		}
	}

	// No tool may claim the lease is enforced on other callers.
	for _, name := range inputLeaseToolNames {
		desc := tools[name].Tool.Description
		for _, banned := range []string{"strict", "advisory", "guarantee", "enforced", "refuses non-holders unconditionally"} {
			if strings.Contains(strings.ToLower(desc), banned) {
				t.Errorf("%s description mentions %q, which overstates what this build does:\n%s", name, banned, desc)
			}
		}
	}

	for _, tc := range []struct {
		tool        string
		mustMention []string
	}{
		{"input_lease_renew", []string{"lease_id", "LEASE_NOT_OWNER", "max_ttl_s", "token"}},
		{"input_lease_release", []string{"lease_id", "LEASE_NOT_OWNER", "token"}},
		{"input_lease_status", []string{"owner_is_caller", "RFC3339", "Never blocks", "lease_id", "token"}},
	} {
		desc := tools[tc.tool].Tool.Description
		for _, want := range tc.mustMention {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description does not mention %q:\n%s", tc.tool, want, desc)
			}
		}
	}

	// Parameter descriptions state the units and the rounding.
	props := tools["input_lease_acquire"].Tool.InputSchema.Properties
	for _, param := range []string{"ttl_s", "wait_s"} {
		desc, _ := props[param].(map[string]any)["description"].(string)
		if lower := strings.ToLower(desc); !strings.Contains(lower, "seconds") || !strings.Contains(desc, "rounded") {
			t.Errorf("input_lease_acquire.%s description = %q, want it to state seconds and rounding", param, desc)
		}
	}
}
