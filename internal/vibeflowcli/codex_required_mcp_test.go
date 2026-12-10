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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// A vibeflow Codex session launched or restarted through tmux must reach the
// agent with the VibeFlow server marked required, just before the init
// prompt; without the server in Codex's config the command stays as before.
func TestCodexVibeflowSessionsRequireTheMCPServer(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	repo := newTestRepo(t, "topic")
	t.Chdir(repo)
	state := t.TempDir()
	t.Setenv("VIBEFLOW_ROOT", state)
	codexHome := filepath.Join(state, "codex-home")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)
	writeCodexConfig := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	socket := fmt.Sprintf("vftest-codexreq-%d-%d", os.Getpid(), time.Now().UnixNano())
	tm := NewTmuxManager(socket)
	t.Cleanup(func() { _, _ = tm.run("kill-server") })
	record := filepath.Join(state, "agent-args")
	binary := filepath.Join(state, "fake-codex")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(record) + "\nsleep 300\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MCP_TOKEN", "") // keep any real token out of the test
	cfg := DefaultConfig()
	cfg.TmuxSocket = socket
	cfg.ServerURL = "http://127.0.0.1:1" // never reach a real server
	cfg.Providers["codex"] = Provider{Binary: binary, LaunchTemplate: "{{.Binary}}{{ if .SkipPermissions }} --yolo{{ end }}"}
	if err := SaveConfig(cfg, ConfigPath()); err != nil {
		t.Fatal(err)
	}
	readArgs := func() string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(record); err == nil && len(data) > 0 {
				return string(data)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("agent did not record arguments")
		return ""
	}
	launch := func(persona string) {
		t.Helper()
		if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		root := &cobra.Command{Use: "vibeflow"}
		root.PersistentFlags().String("config", "", "")
		root.PersistentFlags().String("mcp", "", "")
		root.AddCommand(launchCmd())
		root.SilenceErrors, root.SilenceUsage = true, true
		root.SetArgs([]string{"launch", "--provider", "codex", "--persona", persona, "--project", "demo", "--skip-permissions"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	const requiredThenPrompt = "--yolo\n-c\nmcp_servers.vibeflow.required=true\nInitialize a vibeflow session"

	// Launch: the server is defined, so Codex must wait for it.
	writeCodexConfig("[mcp_servers.vibeflow]\nurl = \"https://example.test/rest/v1/vibeflow/mcp\"\nbearer_token_env_var = \"MCP_TOKEN\"\n")
	launch("developer")
	if args := readArgs(); !strings.Contains(args, requiredThenPrompt) {
		t.Fatalf("launched Codex arguments = %q, want the required flag just before the init prompt", args)
	}

	// Restart re-renders the command and must keep the flag.
	store, cache := NewStore(), NewSessionCache()
	all, err := store.List()
	if err != nil || len(all) != 1 {
		t.Fatalf("launched sessions = %v, %v", all, err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if _, err := RestartSession(all[0], cfg, tm, store, cache, NewProviderRegistry(cfg)); err != nil {
		t.Fatal(err)
	}
	if args := readArgs(); !strings.Contains(args, requiredThenPrompt) {
		t.Fatalf("restarted Codex arguments = %q, want the required flag just before the init prompt", args)
	}

	// The TUI wizard builds its own launch command and must add the flag too.
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	m := Model{config: cfg, tmux: tm, logger: NewLogger(), store: store, cache: cache}
	p, _ := NewProviderRegistry(cfg).Get("codex")
	msg := m.executeLaunch(WizardResult{
		SessionType: "vibeflow", Persona: "qa_lead", ProjectName: "demo", ProviderKey: "codex", Provider: p,
		WorkDir: repo, WorktreeChoice: WorktreeCurrent, Branch: "main", SkipPermissions: true,
	})
	if sm, ok := msg.(sessionsMsg); ok && sm.err != nil {
		t.Fatalf("TUI launch: %v", sm.err)
	}
	if args := readArgs(); !strings.Contains(args, requiredThenPrompt) {
		t.Fatalf("TUI-launched Codex arguments = %q, want the required flag just before the init prompt", args)
	}

	// Without the server in Codex's config the launch command is unchanged:
	// an override for an undefined server would stop Codex from starting.
	writeCodexConfig("[mcp_servers.other]\nurl = \"https://example.test\"\n")
	launch("architect")
	if args := readArgs(); strings.Contains(args, "required") || !strings.Contains(args, "--yolo\nInitialize a vibeflow session") {
		t.Fatalf("Codex arguments without the server = %q, want no required flag", args)
	}
}
