package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestVendorRowProtocolConformance(t *testing.T) {
	for _, tc := range []struct {
		vendor, source string
		base           []string
	}{
		{"autohand", "https://github.com/autohandai/code-cli#interactive-mode", nil},
		{"crush", "https://github.com/charmbracelet/crush#usage", nil},
		{"cline", "https://docs.cline.bot/usage/cli-overview", nil},
		{"gemini-cli", "https://geminicli.com/docs/cli/cli-reference/", nil},
		{"ante", "https://github.com/AntigmaLabs/ante", nil},
		{"openclaw", "https://docs.openclaw.ai/cli/tui", []string{"tui", "--local", "--session"}},
		{"aider", "https://aider.chat/docs/config/options.html", nil},
		{"goose", "https://github.com/block/goose/blob/v1.61.1/crates/goose-cli/src/cli.rs", []string{"session"}},
		{"kilo", "https://kilo.ai/docs/code-with-ai/platforms/cli", nil},
		{"oh-my-pi", "https://omp.sh/docs/headless", nil},
		{"factory-droid", "https://docs.factory.com/droid-cli/cli-reference", nil},
		{"rovo-dev", "https://support.atlassian.com/rovo/docs/rovo-dev-cli-commands/", []string{"rovodev", "run"}},
		{"muse", "https://www.musemuse.dev/docs/muse-code/configuration", nil},
		{"jcode", "https://github.com/1jehuang/jcode", nil},
		{"freebuff", "https://github.com/CodebuffAI/freebuff#quick-start", nil},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			spec := ttySpecFor(tc.vendor)
			argv, _, _ := spawnArgvFor(spec, "", nil)
			injection, err := spec.mcpInjectArgs("/fixture/socket", "/fixture/bridge", "fixture-session")
			if err != nil || len(injection.args)+len(injection.env) != 0 || injection.cleanupPath != "" || injection.cleanupDir != "" ||
				agentReportChannel(tc.vendor) != wire.ReportChannelUnavailable {
				t.Fatalf("standalone launch must omit the work-report channel (%s)", tc.source)
			}
			if len(argv) < len(tc.base) || !slices.Equal(argv[:len(tc.base)], tc.base) {
				t.Fatalf("launch contract from %s: %v", tc.source, argv)
			}
		})
	}
	t.Run("crush composer", func(t *testing.T) {
		const footer = "\n::: \x1b[38;2;236;235;240m \x1b[m\n:::\n\ntab change focus • ctrl+p commands\n"
		for _, tc := range []struct {
			frame, want string
			recognized  bool
		}{
			{" > \x1b[38;2;96;95;107;22mReady...\x1b[m" + footer, "", true},
			{" > \x1b[38;2;236;235;240;22mReady...\x1b[m" + footer, "Ready...", true},
			{" > line 1\n::: line 2\n\ntab change focus", "line1line2", true},
			{" > \x1b[38;2;96;95;107;22mReady...\x1b[m\n:::\n:::\n\ntab focus chat • shift+tab mode", "", true},
			{" > Ready...\n:::\n:::\n\ntab focus chat • shift+tab mode", "Ready...", true},
			{" > Ready...\n\ntab change focus", "", false},
		} {
			if got, ok := tuiInputBox("crush", []byte(tc.frame)); got != tc.want || ok != tc.recognized {
				t.Fatalf("composer = %q, %t; want %q, %t", got, ok, tc.want, tc.recognized)
			}
		}
	})
	t.Run("qwen composer", func(t *testing.T) {
		const hint = "Type your message or @path/to/file"
		for body, want := range map[string]string{
			"\x1b[38;2;108;112;134;49m " + hint + "\x1b[m": "",
			hint + "\u200b": squeezeSpaces(hint),
		} {
			if got, ok := tuiInputBox("qwen-code", []byte("────\n> "+body+"\n────\n")); !ok || got != want {
				t.Fatalf("composer = %q, %t; want %q", got, ok, want)
			}
		}
	})
	for _, tc := range []struct{ vendor, source, config string }{
		{"mistral-vibe", "https://docs.mistral.ai/vibe/code/cli/mcp-servers",
			`VIBE_MCP_SERVERS=[{"args":["mcp-stdio","--socket","/tmp/fixture.sock","--session","fixture-session"],"command":"/tmp/bridge","name":"lumenlan","transport":"stdio"}]`},
		{"mimo-code", "https://github.com/XiaomiMiMo/MiMo-Code/blob/main/packages/cli/src/flag/flag.ts",
			`MIMOCODE_CONFIG_CONTENT={"mcp":{"lumenlan":{"command":["/tmp/bridge","mcp-stdio","--socket","/tmp/fixture.sock","--session","fixture-session"],"enabled":true,"type":"local"}}}`},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			got, err := ttySpecFor(tc.vendor).mcpInjectArgs("/tmp/fixture.sock", "/tmp/bridge", "fixture-session")
			if err != nil || len(got.args) != 0 || got.cleanupPath != "" || !slices.Contains(got.env, tc.config) {
				t.Fatalf("expected process-only MCP config from %s: %v", tc.source, err)
			}
		})
	}
	t.Run("vibe composer and result", func(t *testing.T) {
		const top = "──────────────── accept edits ─\n"
		const bottom = "\n────────────────────────────────\n← sessions"
		for _, draft := range []string{"", "keep this draft"} {
			if got, ok := tuiInputBox("mistral-vibe", []byte(top+"> "+draft+bottom)); !ok || got != squeezeSpaces(draft) {
				t.Fatalf("Vibe composer = %q, %t", got, ok)
			}
		}
		const history = `[{"type":"message","role":"assistant","content":[{"type":"text","text":"answer"}]},{"type":"message","role":"assistant","outcome":{"type":"discarded","cause":"hook"},"content":[{"type":"text","text":"draft"}]}]`
		if got := extractAgentResult("mistral-vibe", history); got != "answer" {
			t.Fatalf("headless answer = %q", got)
		}
		session := &ptySession{tty: ttySpecFor("mistral-vibe")}
		filter := newSecretOutputFilter("fixture", 0)
		session.feedEmu(filter.Filter([]byte("model reply"), "fixture"), 1)
		activity := session.memberOutputNano.Load()
		const cursorBlink = "\x1b[?2026h\x1b[41;3H\x1b[7m\x1b[;m \x1b[m\x1b[0m\x1b[?25l\x1b[41;3H\x1b[?2026l"
		session.feedEmu(filter.Filter([]byte(cursorBlink), "fixture"), 2)
		if activity == 0 || session.memberOutputNano.Load() != activity {
			t.Fatal("a cursor-only repaint changed the time of the last visible output")
		}
	})
	t.Run("pi", func(t *testing.T) {
		// Pi's extension API accepts the same stdio schema as the MCP configuration file.
		res, err := ttySpecFor("pi").mcpInjectServers([]mcpServerCommand{{
			name: mcpServerName, command: "/fixture/bridge", args: []string{"mcp-stdio", "--session", "fixture"},
			env: map[string]string{mcpSessionKeyEnv: "synthetic-secret"},
		}})
		if err != nil || len(res.args) != 2 || res.args[0] != "-e" || res.cleanupDir != filepath.Dir(res.args[1]) {
			t.Fatalf("expected staged extension: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(res.cleanupDir) })
		data, err := os.ReadFile(res.args[1])
		if err != nil {
			t.Fatal(err)
		}
		body := string(data)
		if !strings.Contains(body, "pi.registerMcpServer") ||
			!strings.Contains(body, `"command":"/fixture/bridge"`) ||
			!strings.Contains(body, "${"+mcpSessionKeyEnv+"}") || strings.Contains(body, "synthetic-secret") {
			t.Fatal("extension must configure a stdio bridge and reference the process key")
		}
		for _, draft := range []string{"", "keep this draft"} {
			if got, ok := tuiInputBox("pi", []byte("────────\n"+draft+"\n────────\n/workspace\n0.0%/1.0M (auto) model • high\n")); !ok || got != squeezeSpaces(draft) {
				t.Fatalf("Pi composer = %q, %t", got, ok)
			}
		}
		if _, ok := tuiInputBox("pi", []byte("────────\nTrust project folder?\n────────\n")); ok {
			t.Fatal("project trust menu was mistaken for the composer")
		}
		// D3-8
		if trust := []byte("Trust project folder?\n"); !startingUp("pi", trust, false) || startingUp("pi", trust, true) || !startingUp("codex", []byte("Waiting for startup\n"), true) {
			t.Fatal("startup markers must ignore case, and trust markers only count before the composer is ready")
		}
		args, cleanup, err := agentRows["pi"].headless.oneShot.promptArguments("fixture")
		defer cleanup()
		if err != nil || !slices.Equal(args, []string{"-p", "--mode", "json"}) {
			t.Fatalf("Pi stdin launch: %v, %v", args, err)
		}
	})
	for _, tc := range []struct {
		vendor, source   string
		inline, strict   bool
		settings, keyRef string
	}{
		{vendor: "qwen-code", source: "https://qwenlm.github.io/qwen-code-docs/en/users/features/mcp/"},
		{vendor: "openclaude", source: "https://github.com/Twigpine/openclaude/blob/main/src/main.tsx", strict: true},
		{vendor: "auggie", source: "https://docs.augmentcode.com/cli/integrations#mcp-overrides"},
		{vendor: "amp", source: "https://ampcode.com/docs/cli/execute-mode", inline: true},
		{vendor: "qoder", source: "https://docs.qoder.com/cli/mcp-reference",
			settings: `{"mcp":{"lazyLoad":false}}`, keyRef: "${KITE_MCP_SESSION_KEY}"},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			const credential = "fixture-only-session-secret"
			server := mcpServerCommand{
				name: mcpServerName, command: filepath.Join(t.TempDir(), "bridge"),
				args: []string{"mcp-stdio", "--session", "fixture"},
				env:  map[string]string{mcpSessionKeyEnv: credential},
			}
			spec := ttySpecFor(tc.vendor)
			if _, _, ok := spec.permissionArgs(""); !ok {
				t.Fatal("the registered CLI must support its native default permission mode")
			}
			got, err := spec.mcpInjectServers([]mcpServerCommand{server})
			if err != nil {
				t.Fatal(err)
			}
			type stdioEntry struct {
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			}
			var entries map[string]stdioEntry
			var data []byte
			if tc.inline {
				if got.cleanupPath != "" || len(got.args) != 2 || got.args[0] != "--mcp-config" {
					t.Fatalf("expected an inline server map from %s", tc.source)
				}
				data = []byte(got.args[1])
				err = json.Unmarshal(data, &entries)
			} else {
				t.Cleanup(func() { _ = os.Remove(got.cleanupPath) })
				want := []string{"--mcp-config", got.cleanupPath}
				if tc.settings != "" {
					want = append([]string{"--settings", tc.settings}, want...)
				}
				if tc.strict {
					want = append(want, "--strict-mcp-config")
				}
				if !filepath.IsAbs(got.cleanupPath) || !slices.Equal(got.args, want) {
					t.Fatalf("expected a per-process config file from %s", tc.source)
				}
				data, err = os.ReadFile(got.cleanupPath)
				if err != nil {
					t.Fatal(err)
				}
				var config struct {
					Servers map[string]stdioEntry `json:"mcpServers"`
				}
				err = json.Unmarshal(data, &config)
				entries = config.Servers
			}
			if err != nil {
				t.Fatal(err)
			}
			entry := entries[mcpServerName]
			if len(entries) != 1 || entry.Command != server.command || !slices.Equal(entry.Args, server.args) || entry.Env[mcpSessionKeyEnv] != tc.keyRef {
				t.Fatalf("stdio config does not match %s", tc.source)
			}
			if strings.Contains(string(data), credential) || strings.Contains(strings.Join(got.args, " "), credential) {
				t.Fatal("the session credential appeared in the config or argv")
			}
			if tc.vendor == "qoder" {
				for text, want := range map[string]string{"\x1b[38;2;149;149;143;49m Type your message or @path/to/file\x1b[m": "", "Type your message or @path/to/file": "Typeyourmessageor@path/to/file"} {
					if got, ok := tuiInputBox(tc.vendor, []byte("────\n> "+text+"\n────\n")); !ok || got != want {
						t.Fatalf("Qoder composer = %q, %t", got, ok)
					}
				}
			}
		})
	}
}
