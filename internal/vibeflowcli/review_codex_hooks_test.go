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
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An interactive Codex review starts with hooks off, so Codex never stops on
// its hook-trust question in the new review worktree; without Vera's MCP
// overrides it also stays off a running background server on versions that
// have one. The flags reach the real argv right after the binary, the
// headless review is unchanged, and no other harness gets them.
func TestReviewCodexInteractiveTurnsHooksOff(t *testing.T) {
	isolateReviewHarnessHome(t)
	_, execution := reviewTestRepo(t)
	const userServer = "[mcp_servers.vibeflow]\nurl = \"https://example.test/rest/v1/vibeflow/mcp\"\n"
	for _, tc := range []struct {
		name, version, codexConfig string
		want                       []string // Right after the binary, before --yolo.
	}{
		{"no overrides, background server", "codex-cli 0.175.0", "", []string{"-c", "features.hooks=false", "--no-daemon"}},
		{"no overrides, first background server", "codex-cli 0.160.0", "", []string{"-c", "features.hooks=false", "--no-daemon"}},
		{"no overrides, no background server", "codex-cli 0.154.0", "", []string{"-c", "features.hooks=false"}},
		{"no overrides, unknown version", "something else", "", []string{"-c", "features.hooks=false"}},
		{"MCP overrides", "codex-cli 0.175.0", userServer, []string{"-c", "mcp_servers.vibeflow.enabled=false", "-c", "features.hooks=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codexHome := t.TempDir()
			t.Setenv("CODEX_HOME", codexHome)
			if tc.codexConfig != "" {
				if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tc.codexConfig), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			record := filepath.Join(t.TempDir(), "argv")
			cfg := DefaultConfig()
			fakeReviewHarnesses(t, cfg, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo "+shellQuote(tc.version)+"; exit 0; fi\nprintf '%s\\n' \"$@\" > "+shellQuote(record)+"\n")
			root := t.TempDir()
			spec, err := prepareReviewProvider(context.Background(), cfg, "codex", "", root, execution, &reviewBrief{Digest: strings.Repeat("b", 64)}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(spec.Args, "features.hooks=false") || slices.Contains(spec.Args, "--no-daemon") {
				t.Fatalf("headless Codex review changed: %q", spec.Args)
			}
			if err := makeReviewSpecInteractive(spec, cfg, "codex", "", root, false); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(spec.Binary, spec.Args...)
			cmd.Env = spec.Env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("interactive command %q: %v: %s", spec.Args, err, out)
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			argv := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			want := append(append([]string{}, tc.want...), "--yolo")
			if len(argv) < len(want)+1 || !slices.Equal(argv[:len(want)], want) || !strings.Contains(argv[len(want)], "task.txt") {
				t.Fatalf("interactive Codex argv = %q, want %q then the prompt", argv, want)
			}
		})
	}

	// Claude keeps its own setting-source handling and gets no Codex flags.
	cfg := DefaultConfig()
	fakeReviewHarnesses(t, cfg, "#!/bin/sh\nexit 0\n")
	root := t.TempDir()
	spec, err := prepareReviewProvider(context.Background(), cfg, "claude", "", root, execution, &reviewBrief{Digest: strings.Repeat("b", 64)}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := makeReviewSpecInteractive(spec, cfg, "claude", "", root, false); err != nil {
		t.Fatal(err)
	}
	if command := strings.Join(spec.Args, " "); strings.Contains(command, "features.hooks") || strings.Contains(command, "--no-daemon") {
		t.Fatalf("interactive Claude review got Codex flags: %s", command)
	}
}

func TestParseCodexVersion(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want [3]int
		ok   bool
	}{
		{"codex-cli 0.175.0", [3]int{0, 175, 0}, true},
		{" codex-cli 1.2.3-alpha.1\n", [3]int{1, 2, 3}, true},
		{"codex-cli 0.160", [3]int{}, false},
		{"", [3]int{}, false},
		{"claude 2.1.311", [3]int{}, false},
	} {
		if got, ok := parseCodexVersion(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("parseCodexVersion(%q) = %v, %v; want %v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	for _, tc := range []struct {
		a, b [3]int
		want bool
	}{
		{[3]int{0, 159, 9}, [3]int{0, 160, 0}, true},
		{[3]int{0, 160, 0}, [3]int{0, 160, 0}, false},
		{[3]int{0, 175, 0}, [3]int{0, 160, 0}, false},
		{[3]int{1, 0, 0}, [3]int{0, 160, 0}, false},
	} {
		if got := versionBefore(tc.a, tc.b); got != tc.want {
			t.Errorf("versionBefore(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
