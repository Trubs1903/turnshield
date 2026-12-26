package server

import "testing"

func TestDetectClientFamily(t *testing.T) {
	cases := []struct{ ua, originator, want string }{
		{"pi/1.10.0", "", "pi"},
		{"hermes/0.19.3 (linux)", "", "hermes"},
		{"codex_cli_rs/0.170.0", "", "codex"},
		{"opencode/2.4.4", "", "opencode"},
		{"claude-cli/2.0.1 (external, cli)", "", "claude-code"},
		{"", "codex_cli_rs", "codex_cli_rs"},
		{"", "", "unknown"},
		{"curl/8.5.0", "", "curl"},
		{"python-requests/2.32.3", "", "python"},
	}
	for _, c := range cases {
		got, _ := detectClient(c.ua, c.originator, "/v1/responses", false)
		if got != c.want {
			t.Fatalf("UA %q -> %q, want %q", c.ua, got, c.want)
		}
	}
}

func TestDetectClientVersion(t *testing.T) {
	family, version := detectClient("hermes/0.19.3 (linux)", "", "/v1/responses", false)
	if family != "hermes" || version != "0.19.3" {
		t.Fatalf("got %s/%s", family, version)
	}
	if f, _ := detectClient("unknown-agent/1.0", "", "/v1/responses", true); f != "other" {
		t.Fatalf("unrecognised UA should fall back to other, got %s", f)
	}
}

func TestDetectsCodexExecAndTuiVariants(t *testing.T) {
	for _, ua := range []string{"codex_exec/0.180.0", "codex-tui/0.180.0"} {
		if got, ver := detectClient(ua, "", "/v1/responses", false); got != "codex" || ver != "0.180.0" {
			t.Fatalf("detectClient(%q) = %q %q, want codex 0.180.0", ua, got, ver)
		}
	}
}
