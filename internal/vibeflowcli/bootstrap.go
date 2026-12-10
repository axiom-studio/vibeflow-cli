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
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// defaultBootstrapBaseURL is the VibeFlow base URL used when --base-url is
// omitted.
const defaultBootstrapBaseURL = "https://cloud.axiomstudio.ai"

// mcpEndpointPath is the REST path of the VibeFlow MCP server, appended to the
// base URL to form the endpoint each agent connects to.
const mcpEndpointPath = "/rest/v1/vibeflow/mcp"

// mcpTokenEnvVar is the environment variable every agent config references for
// the VibeFlow MCP bearer token. vibeflow-cli already injects it at launch for
// all providers (see WithMCPTokenEnv), and bootstrap stores the api key into
// the vibeflow-cli config's APIToken so it becomes this value. The token is
// therefore never written into the per-agent config files, except Claude
// Desktop, whose GUI does not inherit the launching shell's environment, and
// Codex, which is commonly started from a plain shell (writeCodexTOMLServer).
const mcpTokenEnvVar = "MCP_TOKEN"

// mcpBearerRef is the substitution string written into agent config headers.
const mcpBearerRef = "Bearer ${" + mcpTokenEnvVar + "}"

// mcpClientTimeoutMS is the per-server client timeout written into agent
// configs that support a timeout field. It must exceed wait_for_work's 115s
// poll window (115000ms) so long polls are not cut short; 300000ms (5 min)
// adds headroom for clock skew.
const mcpClientTimeoutMS = 300000

// bootstrapAgent describes a coding agent whose MCP configuration bootstrap can
// install or remove. JSON agents supply an `entry` builder for the
// mcpServers[name] payload; Codex (codex=true) uses a TOML section instead.
type bootstrapAgent struct {
	key   string                                  // stable CLI identifier, e.g. "claude-cli"
	label string                                  // human-facing name shown in the picker
	path  func() (string, error)                  // absolute config path ("" => unsupported on this OS)
	codex bool                                    // codex uses TOML; entry is nil
	entry func(url, apiKey string) map[string]any // JSON payload for mcpServers[name]
}

// bootstrapAgents returns the supported agents in the order shown to the user.
func bootstrapAgents() []bootstrapAgent {
	return []bootstrapAgent{
		{key: "codex", label: "Codex CLI", path: codexBootstrapConfigPath, codex: true},
		{key: "gemini", label: "Gemini CLI", path: geminiConfigPath, entry: jsonHTTPEntry("http", true)},
		{key: "cursor", label: "Cursor", path: cursorConfigPath, entry: jsonHTTPEntry("streamable-http", true)},
		{key: "claude-cli", label: "Claude CLI", path: claudeCLIConfigPath, entry: jsonHTTPEntry("http", false)},
		{key: "claude-desktop", label: "Claude Desktop", path: claudeDesktopConfigPath, entry: claudeDesktopEntry},
		{key: "kiro", label: "Kiro CLI", path: kiroConfigPath, entry: jsonHTTPEntry("http", true)},
		{key: "copilot", label: "GitHub Copilot CLI", path: copilotConfigPath, entry: copilotEntry},
		// Qwen Code — needed for VibeFlow sessions on the qwen harness.
		{key: "qwen", label: "Qwen Code", path: qwenConfigPath, entry: qwenEntry},
	}
}

// agentAliases maps friendly spellings to canonical agent keys.
var agentAliases = map[string]string{
	"claude":         "claude-cli",
	"claude-code":    "claude-cli",
	"claudecli":      "claude-cli",
	"codex-cli":      "codex",
	"gemini-cli":     "gemini",
	"cursor-agent":   "cursor",
	"claudedesktop":  "claude-desktop",
	"claude_desktop": "claude-desktop",
	"desktop":        "claude-desktop",
	"kiro-cli":       "kiro",
	"copilot-cli":    "copilot",
	"github-copilot": "copilot",
	"qwen-code":      "qwen",
}

func normalizeAgentKey(key string) string {
	if canonical, ok := agentAliases[key]; ok {
		return canonical
	}
	return key
}

// jsonHTTPEntry builds the mcpServers entry for an HTTP/streamable-http agent.
// The bearer token is referenced via ${MCP_TOKEN} rather than embedded.
func jsonHTTPEntry(transport string, withTimeout bool) func(url, apiKey string) map[string]any {
	return func(url, _ string) map[string]any {
		entry := map[string]any{
			"type":    transport,
			"url":     url,
			"headers": map[string]any{"Authorization": mcpBearerRef},
		}
		if withTimeout {
			entry["timeout"] = mcpClientTimeoutMS
		}
		return entry
	}
}

// resolveNpxCommand returns an absolute path to npx, falling back to the bare
// name when it cannot be resolved.
//
// Claude Desktop is a GUI app, so it inherits the launchd/session environment
// rather than the user's shell PATH. On macOS that is /usr/bin:/bin:/usr/sbin:
// /sbin, and npx lives in /opt/homebrew/bin, /usr/local/bin, or an nvm
// directory — none of which are on it. A bare "npx" therefore fails to spawn
// with ENOENT and the server never starts, which presents as "cannot connect".
//
// Writing the absolute path makes this deterministic instead of dependent on how
// the user installed Node. bootstrap re-resolves on every run and the writers are
// idempotent, so a path invalidated by an nvm/volta/fnm switch self-heals on the
// next `vibeflow bootstrap` rather than needing a hand edit. (issue #4336.)
//
// NOTE: this cannot explain an HTTP 401. A 401 means a request reached the
// server, so npx ran and mcp-remote sent the expanded header; a PATH failure
// produces no request at all. See issue #4333.
func resolveNpxCommand() string {
	if p, err := exec.LookPath("npx"); err == nil && filepath.IsAbs(p) {
		return p
	}
	return "npx"
}

// claudeDesktopEntry builds the npx/mcp-remote bridge entry for Claude Desktop.
// The desktop app is a GUI that does not inherit the launching shell, so the
// token must live in the entry's own env block, referenced as ${MCP_TOKEN}.
func claudeDesktopEntry(url, apiKey string) map[string]any {
	return map[string]any{
		"command": resolveNpxCommand(),
		"args":    []any{"-y", "mcp-remote", url, "--header", "Authorization: " + mcpBearerRef},
		"env":     map[string]any{mcpTokenEnvVar: apiKey},
		"timeout": mcpClientTimeoutMS,
	}
}

// install writes the agent's MCP server entry, returning the action taken
// ("created" | "updated" | "unchanged").
func (a bootstrapAgent) install(path, serverName, url, apiKey string) (action, backup string, err error) {
	if a.codex {
		return writeCodexTOMLServer(path, serverName, url, apiKey)
	}
	return writeJSONMCPServer(path, serverName, a.entry(url, apiKey))
}

// remove deletes the agent's MCP server entry, returning the action taken
// ("removed" | "unchanged" | "absent") and the backup path of the prior config.
func (a bootstrapAgent) remove(path, serverName string) (action, backup string, err error) {
	if a.codex {
		return removeCodexTOMLServer(path, serverName)
	}
	return removeJSONMCPServer(path, serverName)
}

// --- config path resolvers ---

func claudeCLIConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".claude.json"), nil
}

func geminiConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".gemini", "settings.json"), nil
}

// kiroConfigPath returns Kiro CLI's user-level MCP config path
// (~/.kiro/settings/mcp.json), matching claudeCLIConfigPath's scope. Kiro
// also supports a workspace-level `<project-root>/.kiro/settings/mcp.json`
// per kiro.dev/docs/cli/mcp/, but vibeflow bootstrap writes user-level
// config for every other CLI agent (claude-cli, cursor, gemini) so a single
// bootstrap run covers all of the user's projects — workspace-level is left
// as a follow-up if per-project Kiro config is ever needed.
func kiroConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".kiro", "settings", "mcp.json"), nil
}

func cursorConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".cursor", "mcp.json"), nil
}

// copilotConfigPath returns Copilot CLI's user-level MCP config path
// (~/.copilot/mcp-config.json, verified on v1.0.79 — the path is named in
// `copilot --additional-mcp-config`'s help text and written by `copilot mcp
// add`). Copilot also loads workspace configs (.mcp.json / .github/mcp.json),
// but bootstrap writes user-level config for every agent so a single run
// covers all of the user's projects. COPILOT_HOME overrides are not resolved,
// matching the fixed-path precedent of the other resolvers here. Distinct
// from copilotUserConfigPath (config.json, first-run state — see copilot.go).
func copilotConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".copilot", "mcp-config.json"), nil
}

// copilotEntry builds the mcpServers entry for Copilot CLI: the standard
// HTTP entry (Bearer ${MCP_TOKEN} reference expands from the process env at
// connect time — verified on v1.0.79) plus copilot's `tools` filter, which
// `copilot mcp add` always writes; "*" enables every tool the server offers.
func copilotEntry(url, apiKey string) map[string]any {
	entry := jsonHTTPEntry("http", true)(url, apiKey)
	entry["tools"] = []any{"*"}
	return entry
}

// qwenConfigPath returns Qwen Code's user-level settings file
// (~/.qwen/settings.json), the file `qwen mcp add -s user` writes. Like the
// other resolvers, bootstrap writes user-level config so one run covers every
// project. The file also holds unrelated qwen settings; the shared JSON writer
// only touches mcpServers[name].
func qwenConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".qwen", "settings.json"), nil
}

// qwenEntry builds the mcpServers entry for Qwen Code in its own format:
// streamable HTTP is declared with `httpUrl` (a plain `url` means SSE), exactly
// as `qwen mcp add -t http` writes it — verified on qwen 0.24.0, where
// `qwen mcp list` reports the server Connected and ${MCP_TOKEN} expands from
// the session env. The timeout matches the other agents so a long
// wait_for_work poll is never cut short.
func qwenEntry(url, _ string) map[string]any {
	return map[string]any{
		"httpUrl": url,
		"headers": map[string]any{"Authorization": mcpBearerRef},
		"timeout": mcpClientTimeoutMS,
	}
}

// codexBootstrapConfigPath reuses CodexConfigPath so a custom --root keeps the
// codex MCP config isolated under the root directory, matching the existing
// codex session-launch behavior.
func codexBootstrapConfigPath() (string, error) {
	p := CodexConfigPath()
	if p == "" {
		return "", fmt.Errorf("resolve codex config path: home directory unavailable")
	}
	return p, nil
}

// claudeDesktopConfigPath returns the OS-specific Claude Desktop config path.
func claudeDesktopConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json"), nil
	case "windows":
		if dir := os.Getenv("APPDATA"); dir != "" {
			return filepath.Join(dir, "Claude", "claude_desktop_config.json"), nil
		}
		return filepath.Join(home, "AppData", "Roaming", "Claude", "claude_desktop_config.json"), nil
	default:
		return filepath.Join(home, ".config", "Claude", "claude_desktop_config.json"), nil
	}
}

// bootstrapMCPURL builds the MCP endpoint URL from a base URL.
func bootstrapMCPURL(baseURL string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/") + mcpEndpointPath
}

// --- JSON mcpServers helpers (claude-cli, claude-desktop, gemini, cursor, kiro, copilot) ---

// writeJSONMCPServer loads (or creates) a JSON config file, sets
// mcpServers[serverName] to entry, and writes it back — preserving every other
// top-level key and sibling MCP server.
func writeJSONMCPServer(path, serverName string, entry map[string]any) (action, backup string, err error) {
	existed := ConfigFileExists(path)
	root, err := readJSONObject(path)
	if err != nil {
		return "", "", err
	}
	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if existed && equalJSON(servers[serverName], entry) {
		return "unchanged", "", nil
	}
	servers[serverName] = entry
	root["mcpServers"] = servers
	backup, err = writeJSONObject(path, root)
	if err != nil {
		return "", "", err
	}
	if existed {
		return "updated", backup, nil
	}
	return "created", backup, nil
}

// removeJSONMCPServer deletes mcpServers[serverName] from a JSON config file,
// leaving all sibling servers and other keys intact.
func removeJSONMCPServer(path, serverName string) (action, backup string, err error) {
	if !ConfigFileExists(path) {
		return "absent", "", nil
	}
	root, err := readJSONObject(path)
	if err != nil {
		return "", "", err
	}
	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		return "unchanged", "", nil
	}
	if _, ok := servers[serverName]; !ok {
		return "unchanged", "", nil
	}
	delete(servers, serverName)
	root["mcpServers"] = servers
	backup, err = writeJSONObject(path, root)
	if err != nil {
		return "", "", err
	}
	return "removed", backup, nil
}

func readJSONObject(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return map[string]any{}, nil
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		// Gemini CLI and Qwen Code both accept comments in settings.json and
		// users do annotate these files, so a commented file must not stop
		// bootstrap. Retry without the comments; anything still invalid
		// reports the original parse error.
		stripped := stripJSONComments(data)
		if len(stripped) == len(data) || json.Unmarshal(stripped, &root) != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		// Writing the file back re-encodes it, which drops the comments. The
		// previous file is kept (see writeConfigFileWithBackup).
		warnf("%s contains comments; they are not preserved when vibeflow rewrites the file (the previous version is backed up under %s)", path, filepath.Join(RootDir(), ".backup"))
	}
	if root == nil {
		root = map[string]any{}
	}
	return root, nil
}

// stripJSONComments removes // line and /* */ block comments from JSONC,
// leaving comment markers inside strings alone (a URL's "//", say). Returns
// the input unchanged when it holds no comments.
func stripJSONComments(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString, escaped := false, false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
			out = append(out, c)
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				i++
			}
			i-- // the loop's i++ re-reads the newline, keeping line breaks
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			i += 2
			for i+1 < len(data) && !(data[i] == '*' && data[i+1] == '/') {
				i++
			}
			i++ // skip the closing "/"
		default:
			out = append(out, c)
		}
	}
	return out
}

func writeJSONObject(path string, root map[string]any) (string, error) {
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", path, err)
	}
	data = append(data, '\n')
	return writeConfigFileWithBackup(path, data)
}

// --- backup-before-write ---

// backupConfigFile copies an existing config file into <RootDir>/.backup before
// it is modified, so a bootstrap/uninstall run never destroys the prior config
// irretrievably. Returns the backup path, or "" when the source does not exist
// (a freshly-created file has nothing to back up).
func backupConfigFile(path string) (string, error) {
	if !ConfigFileExists(path) {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s for backup: %w", path, err)
	}
	// 0700: these are snapshots of config files that may carry bearer tokens.
	// The files themselves are 0600, but the directory listing should not be
	// world-readable either (issue #4546).
	backupDir := filepath.Join(RootDir(), ".backup")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup dir %s: %w", backupDir, err)
	}
	dst := filepath.Join(backupDir, filepath.Base(path)+"."+backupTimestamp()+".bak")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return "", fmt.Errorf("write backup %s: %w", dst, err)
	}
	return dst, nil
}

// backupTimestamp returns a sortable UTC timestamp with nanosecond precision so
// two backups of the same file in quick succession (e.g. repeated bootstrap
// runs within the same second) never collide and overwrite each other.
func backupTimestamp() string {
	return time.Now().UTC().Format("20060102T150405.000000000")
}

// writeConfigFileWithBackup backs up an existing file (into <RootDir>/.backup),
// then writes data to path. Returns the backup path ("" when the file did not
// previously exist). 0o600: config files may carry bearer tokens (e.g. Claude
// Desktop's env block).
func writeConfigFileWithBackup(path string, data []byte) (string, error) {
	backup, err := backupConfigFile(path)
	if err != nil {
		return "", err
	}
	// MkdirAll applies 0700 only to directories it creates and is a no-op on
	// ones that already exist, which is exactly the rule we want: harden what
	// we make, never re-mode what the user already had. Do NOT add a chmod
	// here - for claude-cli the config is ~/.claude.json, so dir is $HOME
	// itself, and an unconditional chmod silently re-modes the user's home
	// directory (issue #4559, regression from a916f29).
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create dir for %s: %w", path, err)
	}
	// Atomic write: write to a temp file in the same directory (so the rename
	// stays within one filesystem) and rename into place. os.CreateTemp opens
	// with O_EXCL and a random suffix, which is what makes this safe: a fixed
	// `path + ".tmp"` written via os.WriteFile has neither O_EXCL nor
	// O_NOFOLLOW, so an attacker who can write to dir could pre-plant that
	// name as a symlink and the write would follow it - leaking whatever the
	// config carries, including bearer tokens (issue #4546). os.CreateTemp
	// also creates with 0600, so the mode requirement above is preserved.
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*")
	if err != nil {
		return "", fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("write temp file %s for %s: %w", tmp, path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("close temp file %s for %s: %w", tmp, path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rename %s -> %s: %w", tmp, path, err)
	}
	return backup, nil
}

// equalJSON reports whether two values serialize to identical JSON. json.Marshal
// sorts map keys, so the comparison is field-order independent, and numeric
// types compare by value (int 300000 == float64 300000 from a round-trip).
func equalJSON(a, b any) bool {
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return string(ab) == string(bb)
}

// --- Codex TOML helpers (line-based; no external dependency) ---

// writeCodexTOMLServer upserts a [mcp_servers.<name>] section into the Codex
// TOML config, preserving every other section, key, comment, and ordering.
//
// The api key is written as a static Authorization header rather than
// referenced through bearer_token_env_var: a codex started from a plain shell
// has no MCP_TOKEN, and Codex's shared background server keeps the
// environment it started with, so an env-var reference fails outside
// vibeflow-cli until the user exports the token and restarts that server.
// The file is written owner-only (writeConfigFileWithBackup).
func writeCodexTOMLServer(path, serverName, url, apiKey string) (action, backup string, err error) {
	existed := ConfigFileExists(path)
	content := ""
	if existed {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", "", fmt.Errorf("read %s: %w", path, err)
		}
		content = string(b)
	}
	header := codexSectionHeader(serverName)
	body := []string{
		fmt.Sprintf("url = %q", url),
		"http_headers = { Authorization = " + tomlBasicString("Bearer "+apiKey) + " }",
	}
	updated, changed := upsertTOMLSection(content, header, body)
	if existed && !changed {
		return "unchanged", "", nil
	}
	backup, err = writeConfigFileWithBackup(path, []byte(updated))
	if err != nil {
		return "", "", err
	}
	if existed {
		return "updated", backup, nil
	}
	return "created", backup, nil
}

// removeCodexTOMLServer deletes a [mcp_servers.<name>] section from the Codex
// TOML config, leaving all other sections intact.
func removeCodexTOMLServer(path, serverName string) (action, backup string, err error) {
	if !ConfigFileExists(path) {
		return "absent", "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", path, err)
	}
	updated, changed := removeTOMLSection(string(b), codexSectionHeader(serverName))
	if !changed {
		return "unchanged", "", nil
	}
	backup, err = writeConfigFileWithBackup(path, []byte(updated))
	if err != nil {
		return "", "", err
	}
	return "removed", backup, nil
}

// tomlBasicString quotes s as a TOML basic string. Unlike Go's %q it never
// emits \x escapes, which TOML rejects, so any key yields a loadable config.
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func codexSectionHeader(serverName string) string {
	return "[mcp_servers." + serverName + "]"
}

// upsertTOMLSection replaces the body of an existing `header` section (the lines
// from the header up to the next section header or EOF) with header+body, or
// appends a new section when the header is absent. Trailing blank lines inside
// the replaced section are preserved. Returns the new content and whether it
// differs from the input.
func upsertTOMLSection(content, header string, body []string) (string, bool) {
	lines := strings.Split(content, "\n")
	headerIdx := indexOfTrimmed(lines, header)
	newSection := append([]string{header}, body...)

	if headerIdx == -1 {
		trimmed := strings.TrimRight(content, "\n")
		var b strings.Builder
		if trimmed != "" {
			b.WriteString(trimmed)
			b.WriteString("\n\n")
		}
		b.WriteString(strings.Join(newSection, "\n"))
		b.WriteString("\n")
		out := b.String()
		return out, out != content
	}

	endIdx := nextSectionIndex(lines, headerIdx+1)
	section := lines[headerIdx:endIdx]
	trailingBlanks := countTrailingBlanks(section)

	replacement := make([]string, 0, len(newSection)+trailingBlanks)
	replacement = append(replacement, newSection...)
	for i := 0; i < trailingBlanks; i++ {
		replacement = append(replacement, "")
	}

	out := make([]string, 0, len(lines))
	out = append(out, lines[:headerIdx]...)
	out = append(out, replacement...)
	out = append(out, lines[endIdx:]...)
	result := strings.Join(out, "\n")
	return result, result != content
}

// removeTOMLSection deletes the `header` section and any blank lines that
// immediately precede it (to avoid leaving a double blank gap).
func removeTOMLSection(content, header string) (string, bool) {
	lines := strings.Split(content, "\n")
	headerIdx := indexOfTrimmed(lines, header)
	if headerIdx == -1 {
		return content, false
	}
	endIdx := nextSectionIndex(lines, headerIdx+1)
	startIdx := headerIdx
	for startIdx > 0 && strings.TrimSpace(lines[startIdx-1]) == "" {
		startIdx--
	}
	out := make([]string, 0, len(lines))
	out = append(out, lines[:startIdx]...)
	out = append(out, lines[endIdx:]...)
	return strings.Join(out, "\n"), true
}

func indexOfTrimmed(lines []string, target string) int {
	for i, line := range lines {
		if strings.TrimSpace(line) == target {
			return i
		}
	}
	return -1
}

// nextSectionIndex returns the index of the next TOML section header at or after
// `from`, or len(lines) if none remain.
func nextSectionIndex(lines []string, from int) int {
	for i := from; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "[") {
			return i
		}
	}
	return len(lines)
}

func countTrailingBlanks(section []string) int {
	n := 0
	for i := len(section) - 1; i >= 1; i-- { // i >= 1: never count the header line
		if strings.TrimSpace(section[i]) == "" {
			n++
		} else {
			break
		}
	}
	return n
}

// --- vibeflow-cli config setup ---

// setupInitialConfig writes the initial vibeflow-cli config at cfgPath, storing
// the api key as APIToken (which vibeflow-cli injects as MCP_TOKEN at launch),
// the base URL as ServerURL, and the MCP server name. Existing config values
// are loaded first and preserved.
func setupInitialConfig(cfgPath, baseURL, apiKey, serverName string) (action, backup string, err error) {
	existed := ConfigFileExists(cfgPath)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return "", "", err
	}
	// Snapshot the loaded state so an identical re-run can be detected. Compare
	// against the post-load struct, not a re-read of the file: LoadConfig
	// deliberately blanks TmuxSocket (see its comment), so a file comparison
	// would always look changed.
	before := *cfg

	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	cfg.APIToken = strings.TrimSpace(apiKey)
	if serverName != "" {
		cfg.MCPToolName = serverName
	}

	// Match the two sibling writers (writeJSONMCPServer, writeCodexTOMLServer):
	// report "unchanged" and skip the backup when nothing actually differs.
	// Without this, every re-run left another 0600 backup copy of the API key on
	// disk and reported "(updated)" while the agent configs correctly reported
	// "unchanged".
	if existed && equalJSON(before, *cfg) {
		return "unchanged", "", nil
	}

	if existed {
		// Back up before SaveConfig overwrites. SaveConfig is shared with other
		// callers (wizard, migrations) and must stay backup-free, so the backup
		// lives here in the bootstrap path only.
		if backup, err = backupConfigFile(cfgPath); err != nil {
			return "", "", err
		}
	}
	if err := SaveConfig(cfg, cfgPath); err != nil {
		return "", "", err
	}
	if existed {
		return "updated", backup, nil
	}
	return "created", backup, nil
}

// --- agent selection ---

func selectBootstrapAgents(cmd *cobra.Command, agents []bootstrapAgent, csv string, all bool) ([]bootstrapAgent, error) {
	if all {
		return agents, nil
	}
	if strings.TrimSpace(csv) != "" {
		return resolveAgentsCSV(agents, csv)
	}
	return promptBootstrapAgents(cmd, agents)
}

func resolveAgentsCSV(agents []bootstrapAgent, csv string) ([]bootstrapAgent, error) {
	byKey := make(map[string]bootstrapAgent, len(agents))
	for _, a := range agents {
		byKey[a.key] = a
	}
	var out []bootstrapAgent
	seen := make(map[string]bool)
	for _, raw := range strings.Split(csv, ",") {
		key := normalizeAgentKey(strings.ToLower(strings.TrimSpace(raw)))
		if key == "" {
			continue
		}
		a, ok := byKey[key]
		if !ok {
			return nil, fmt.Errorf("unknown agent %q (valid: %s)", strings.TrimSpace(raw), strings.Join(agentKeys(agents), ", "))
		}
		if !seen[key] {
			out = append(out, a)
			seen[key] = true
		}
	}
	return out, nil
}

// agentsFlagUsage builds the --agents help text from the live agent registry, so
// the advertised list cannot drift from the supported one. It previously omitted
// kiro (issue #4334), leaving no way to discover it from the CLI.
func agentsFlagUsage(verb string) string {
	return fmt.Sprintf("Comma-separated agents to %s (%s); skips the interactive picker",
		verb, strings.Join(agentKeys(bootstrapAgents()), ","))
}

// agentLabels returns the human-facing labels in registry order, for prose that
// lists the supported agents. Same reason as agentsFlagUsage: #4334 was filed
// because a hardcoded list went stale, and the first fix only derived the flag
// help — the Long description two lines above it still enumerated five agents,
// so `--help` printed two contradictory lists at once.
func agentLabels(agents []bootstrapAgent) []string {
	labels := make([]string, len(agents))
	for i, a := range agents {
		labels[i] = a.label
	}
	return labels
}

func agentKeys(agents []bootstrapAgent) []string {
	keys := make([]string, len(agents))
	for i, a := range agents {
		keys[i] = a.key
	}
	return keys
}

// promptBootstrapAgents shows a numbered picker and reads one line of input.
func promptBootstrapAgents(cmd *cobra.Command, agents []bootstrapAgent) ([]bootstrapAgent, error) {
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Select coding agents to configure for the VibeFlow MCP server:")
	for i, a := range agents {
		fmt.Fprintf(out, "  [%d] %s\n", i+1, a.label)
	}
	fmt.Fprint(out, "Enter numbers (comma/space separated), 'a' for all, or 'q' to cancel: ")

	reader := bufio.NewReader(cmd.InOrStdin())
	line, err := reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return nil, fmt.Errorf("read selection: %w", err)
	}
	return parseAgentSelection(line, agents)
}

// parseAgentSelection parses a picker response into the chosen agents. An empty
// response, 'q', or 'quit' selects nothing; 'a' or 'all' selects everything.
func parseAgentSelection(line string, agents []bootstrapAgent) ([]bootstrapAgent, error) {
	line = strings.TrimSpace(strings.ToLower(line))
	switch line {
	case "", "q", "quit":
		return nil, nil
	case "a", "all":
		return agents, nil
	}
	fields := strings.FieldsFunc(line, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	var out []bootstrapAgent
	seen := make(map[int]bool)
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > len(agents) {
			return nil, fmt.Errorf("invalid selection %q (choose 1-%d, 'a', or 'q')", f, len(agents))
		}
		if !seen[n] {
			out = append(out, agents[n-1])
			seen[n] = true
		}
	}
	return out, nil
}

// --- change reporting ---

type bootstrapChange struct {
	target string
	path   string
	action string
	backup string
}

func printBootstrapChanges(out io.Writer, heading string, changes []bootstrapChange) {
	fmt.Fprintln(out, heading)
	for _, c := range changes {
		fmt.Fprintf(out, "  %-16s %-11s %s\n", c.target, "("+c.action+")", c.path)
		if c.backup != "" {
			fmt.Fprintf(out, "  %-16s %-11s backed up to %s\n", "", "", c.backup)
		}
	}
}

// --- commands ---

func bootstrapCmd() *cobra.Command {
	var apiKey, baseURL, agentsCSV string
	var allAgents bool

	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Configure the VibeFlow MCP server for your coding agents",
		Long: fmt.Sprintf(`Configure the VibeFlow MCP server for your coding agents and write the
initial vibeflow-cli config.

You will be prompted for which agents to configure (%s) unless --agents or --all
is supplied. Each agent's config references the token via the MCP_TOKEN
environment variable, which vibeflow-cli injects at launch; the --api-key value
is stored in the vibeflow-cli config. Codex and Claude Desktop get the key in
their own config instead, so they also work when started directly.`, strings.Join(agentLabels(bootstrapAgents()), ", ")),
		RunE: func(cmd *cobra.Command, args []string) error {
			apiKey = strings.TrimSpace(apiKey)
			if apiKey == "" {
				return fmt.Errorf("--api-key is required")
			}
			if strings.TrimSpace(baseURL) == "" {
				baseURL = defaultBootstrapBaseURL
			}
			serverName := resolveMCPServerName(cmd)
			cfgPath := resolveConfigPath(cmd)

			agents := bootstrapAgents()
			selected, err := selectBootstrapAgents(cmd, agents, agentsCSV, allAgents)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if len(selected) == 0 {
				fmt.Fprintln(out, "No agents selected; nothing to do.")
				return nil
			}

			url := bootstrapMCPURL(baseURL)
			var changes []bootstrapChange

			// 1. vibeflow-cli config: stores the api key (becomes MCP_TOKEN at
			//    launch) and honors --root/--mcp.
			cfgAction, cfgBackup, err := setupInitialConfig(cfgPath, baseURL, apiKey, serverName)
			if err != nil {
				return fmt.Errorf("setup vibeflow-cli config: %w", err)
			}
			changes = append(changes, bootstrapChange{target: "vibeflow-cli", path: cfgPath, action: cfgAction, backup: cfgBackup})

			// 2. Per-agent MCP config.
			haveClaudeCLI := false
			for _, a := range selected {
				if a.key == "claude-cli" {
					haveClaudeCLI = true
				}
				path, err := a.path()
				if err != nil {
					return fmt.Errorf("%s: %w", a.label, err)
				}
				if path == "" {
					changes = append(changes, bootstrapChange{target: a.label, path: "(unsupported on this OS)", action: "skipped"})
					continue
				}
				action, backup, err := a.install(path, serverName, url, apiKey)
				if err != nil {
					return fmt.Errorf("%s: %w", a.label, err)
				}
				changes = append(changes, bootstrapChange{target: a.label, path: path, action: action, backup: backup})
			}

			printBootstrapChanges(out, "Bootstrap complete. Changes:", changes)
			// 3. Onboarding: report this checkout when run inside one (best effort).
			if dir, err := os.Getwd(); err == nil {
				reportBootstrapClone(out, baseURL, apiKey, dir)
			}
			if haveClaudeCLI {
				fmt.Fprintf(out, "\nNote: Claude CLI honors the MCP_TIMEOUT env var (not a per-server timeout).\n"+
					"      If you configure long wait_for_work polls, export MCP_TIMEOUT=%d.\n", mcpClientTimeoutMS)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&apiKey, "api-key", "", "VibeFlow API key (required)")
	cmd.Flags().StringVar(&baseURL, "base-url", defaultBootstrapBaseURL, "VibeFlow base URL")
	cmd.Flags().StringVar(&agentsCSV, "agents", "", agentsFlagUsage("configure"))
	cmd.Flags().BoolVar(&allAgents, "all", false, "Configure all supported agents (skips the interactive picker)")
	return cmd
}

func uninstallCmd() *cobra.Command {
	var agentsCSV string
	var allAgents bool

	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the VibeFlow MCP server config that bootstrap installed",
		Long: `Remove the VibeFlow MCP server entry from your coding agents' config files.

Only the VibeFlow server entry is removed; sibling MCP servers and all other
config keys are preserved. You will be prompted for which agents to clean unless
--agents or --all is supplied.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			serverName := resolveMCPServerName(cmd)
			agents := bootstrapAgents()
			selected, err := selectBootstrapAgents(cmd, agents, agentsCSV, allAgents)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if len(selected) == 0 {
				fmt.Fprintln(out, "No agents selected; nothing to do.")
				return nil
			}

			var changes []bootstrapChange
			for _, a := range selected {
				path, err := a.path()
				if err != nil {
					return fmt.Errorf("%s: %w", a.label, err)
				}
				if path == "" {
					changes = append(changes, bootstrapChange{target: a.label, path: "(unsupported on this OS)", action: "skipped"})
					continue
				}
				action, backup, err := a.remove(path, serverName)
				if err != nil {
					return fmt.Errorf("%s: %w", a.label, err)
				}
				changes = append(changes, bootstrapChange{target: a.label, path: path, action: action, backup: backup})
			}

			printBootstrapChanges(out, "Uninstall complete. Changes:", changes)
			return nil
		},
	}

	cmd.Flags().StringVar(&agentsCSV, "agents", "", agentsFlagUsage("clean"))
	cmd.Flags().BoolVar(&allAgents, "all", false, "Remove from all supported agents (skips the interactive picker)")
	return cmd
}

// resolveMCPServerName returns the MCP server name from --mcp, defaulting to
// DefaultMCPToolName.
func resolveMCPServerName(cmd *cobra.Command) string {
	if f := cmd.Flags().Lookup("mcp"); f != nil {
		if v := strings.TrimSpace(f.Value.String()); v != "" {
			return v
		}
	}
	return DefaultMCPToolName
}

// resolveConfigPath returns the vibeflow-cli config path from --config,
// defaulting to ConfigPath() (which honors --root).
func resolveConfigPath(cmd *cobra.Command) string {
	if f := cmd.Flags().Lookup("config"); f != nil {
		if v := strings.TrimSpace(f.Value.String()); v != "" {
			return v
		}
	}
	return ConfigPath()
}
