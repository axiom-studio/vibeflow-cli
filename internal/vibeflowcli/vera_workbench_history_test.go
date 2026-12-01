package vibeflowcli

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

const veraWorkbenchHistoryCommand = "exec sleep 301"

// veraWorkbenchFixture starts an isolated tmux server with a Vera-like
// session (listener plus a tagged history list on its right, as
// startVeraHistoryPane leaves it) and a plain agent session.
func veraWorkbenchFixture(t *testing.T, recordCommand bool) (tm *TmuxManager, vera, dev, listener, history string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	orphanFixtureSeq++
	tm = NewTmuxManager("vftest-vera-hist-" + itoa(os.Getpid()) + "-" + itoa(orphanFixtureSeq))
	_, _ = tm.run("kill-server")
	t.Cleanup(func() { _, _ = tm.run("kill-server") })
	if err := tm.EnsureServer(); err != nil {
		t.Skipf("cannot start tmux server: %v", err)
	}
	dir := t.TempDir()
	for _, n := range []string{"vera", "dev"} {
		if err := tm.CreateSessionWithOpts(SessionOpts{Name: n, Provider: "claude", WorkDir: dir, Command: "sleep 300"}); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
	}
	vera, dev = tm.FullSessionName("claude", "vera"), tm.FullSessionName("claude", "dev")
	listener, err := tm.agentPaneID(vera)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tm.run(veraHistorySplitArgs(listener, dir, veraWorkbenchHistoryCommand)...)
	if err != nil {
		t.Fatalf("split history: %v: %s", err, out)
	}
	history = strings.TrimSpace(out)
	if _, err := tm.run("set-option", "-p", "-t", history, "@vibeflow_vera_history", "1"); err != nil {
		t.Fatal(err)
	}
	if recordCommand {
		if err := recordVeraHistoryCommand(tm, history, veraWorkbenchHistoryCommand); err != nil {
			t.Fatal(err)
		}
	}
	return tm, vera, dev, listener, history
}

type veraTestPane struct {
	id                       string
	left, top, width, height int
	history, copy, keep      string
	header, start            string
}

func veraTestPanes(t *testing.T, tm *TmuxManager, target string) []veraTestPane {
	t.Helper()
	out, err := tm.run("list-panes", "-t", target, "-F", "#{pane_id}\t#{pane_left}\t#{pane_top}\t#{pane_width}\t#{pane_height}\t#{@vibeflow_vera_history}\t#{"+workbenchHistoryOption+"}\t#{"+workbenchPlaceholderOption+"}\t#{@vfheader}\t#{pane_start_command}")
	if err != nil {
		t.Fatalf("list panes of %s: %v", target, err)
	}
	var panes []veraTestPane
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(line, "\t", 10)
		n := func(i int) int { v, _ := strconv.Atoi(f[i]); return v }
		panes = append(panes, veraTestPane{id: f[0], left: n(1), top: n(2), width: n(3), height: n(4), history: f[5], copy: f[6], keep: f[7], header: f[8], start: strings.Trim(f[9], `"`)})
	}
	return panes
}

// assertHistoryCopyBeside checks the listener's window shows exactly one
// review history list, the workbench's own copy, directly on its right.
func assertHistoryCopyBeside(t *testing.T, tm *TmuxManager, listener string) string {
	t.Helper()
	var l, c *veraTestPane
	tagged := 0
	panes := veraTestPanes(t, tm, listener)
	for i := range panes {
		p := &panes[i]
		if p.id == listener {
			l = p
		}
		if p.history == "1" {
			tagged++
			c = p
		}
	}
	if l == nil || c == nil || tagged != 1 {
		t.Fatalf("want the listener and one history list in its window, got %+v", panes)
	}
	if c.copy != "1" || c.keep != "1" || c.header == "" || c.start != veraWorkbenchHistoryCommand {
		t.Fatalf("history pane is not the workbench's disposable copy: %+v", *c)
	}
	if c.left != l.left+l.width+1 || c.top != l.top || c.height != l.height {
		t.Fatalf("history copy is not directly right of the listener: listener %+v copy %+v", *l, *c)
	}
	if share := c.width * 100 / (l.width + c.width + 1); share < 25 || share > 35 {
		t.Fatalf("history copy takes %d%% of the listener's cell, want about 30%%", share)
	}
	return c.id
}

// paneExists reports whether any session still has the pane. display-message
// on a closed pane id exits 0 with empty output, so it cannot tell.
func paneExists(t *testing.T, tm *TmuxManager, pane string) bool {
	t.Helper()
	out, err := tm.run("list-panes", "-a", "-F", "#{pane_id}")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains("\n"+out+"\n", "\n"+pane+"\n")
}

// assertVeraRestored checks Vera's own window is back as it was launched:
// the original listener on the left and the original history on the right.
func assertVeraRestored(t *testing.T, tm *TmuxManager, vera, listener, history string) {
	t.Helper()
	panes := veraTestPanes(t, tm, vera+":0")
	if len(panes) != 2 || panes[0].id != listener || panes[1].id != history || panes[1].left <= panes[0].left {
		t.Fatalf("Vera window after restore = %+v, want listener %s left of history %s", panes, listener, history)
	}
	if tm.HasSession(workbenchHolderName) {
		t.Fatal("workbench holder survived restore")
	}
}

func TestVeraWorkbench_ShowsReviewHistoryBesideTheListenerAndRestores(t *testing.T) {
	tm, vera, dev, listener, history := veraWorkbenchFixture(t, true)
	devPane, _ := tm.agentPaneID(dev)
	comp, err := tm.ComposeWorkbench([]string{vera, dev}, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	copyPane := assertHistoryCopyBeside(t, tm, listener)
	// The original keeps running, hidden, in Vera's own session.
	if owner, _ := tm.run("display-message", "-p", "-t", history, "#{session_name}\t#{pane_dead}"); strings.TrimSpace(owner) != vera+"\t0" {
		t.Fatalf("original history list moved or stopped: %q", owner)
	}
	// Browse keys typed into the listener reach the visible copy.
	var sentTo string
	forwardVeraKeys(func(args ...string) (string, error) {
		if args[0] == "send-keys" {
			sentTo = args[2]
		}
		return tm.run(args...)
	}, listener, []byte("\x1b[B"))
	if sentTo != copyPane {
		t.Fatalf("browse keys went to %q, want the visible copy %q", sentTo, copyPane)
	}

	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if paneExists(t, tm, copyPane) {
		t.Fatal("workbench history copy outlived restore")
	}
	assertVeraRestored(t, tm, vera, listener, history)
	if got, _ := tm.agentPaneID(dev); got != devPane {
		t.Fatalf("plain agent pane after restore = %s, want %s", got, devPane)
	}
}

// The multi-project workbench tiles Vera with her project's agents; the list
// is added after tiling, so it stays beside her rather than in a grid cell.
func TestVeraWorkbench_ProjectWorkbenchKeepsTheHistoryBesideItsListener(t *testing.T) {
	tm, vera, dev, listener, history := veraWorkbenchFixture(t, true)
	comp, err := tm.composeProjectWorkbench([]WorkbenchProject{{Label: "repo", Sessions: []string{dev, vera}}}, "repo", nil, false)
	if err != nil {
		t.Fatalf("composeProjectWorkbench: %v", err)
	}
	assertHistoryCopyBeside(t, tm, listener)
	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	assertVeraRestored(t, tm, vera, listener, history)
}

func TestVeraWorkbench_CrashedWorkbenchRecoversWithoutStrandingTheCopy(t *testing.T) {
	tm, vera, dev, listener, history := veraWorkbenchFixture(t, true)
	if _, err := tm.ComposeWorkbench([]string{vera, dev}, nil); err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	copyPane := assertHistoryCopyBeside(t, tm, listener)
	if n := tm.holderAgentPanes(workbenchHolderName); n != 2 {
		t.Fatalf("holder agent panes = %d, want the 2 agents (the copy is disposable)", n)
	}
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.run("set-option", "-t", workbenchHolderName, workbenchOwnerOption, itoa(dead.Process.Pid)); err != nil {
		t.Fatal(err)
	}
	recovered, err := tm.RecoverOrphanedWorkbench(workbenchHolderName)
	if err != nil || len(recovered) != 2 {
		t.Fatalf("RecoverOrphanedWorkbench = %v, %v; want both sessions", recovered, err)
	}
	if paneExists(t, tm, copyPane) {
		t.Fatal("history copy stranded after recovery")
	}
	assertVeraRestored(t, tm, vera, listener, history)
}

// A Vera session started before its history command was recorded composes
// exactly as before: listener only, no copy, no error.
func TestVeraWorkbench_SessionWithoutRecordedCommandComposesAsBefore(t *testing.T) {
	tm, vera, dev, listener, history := veraWorkbenchFixture(t, false)
	comp, err := tm.ComposeWorkbench([]string{vera, dev}, nil)
	if err != nil {
		t.Fatalf("ComposeWorkbench: %v", err)
	}
	for _, p := range veraTestPanes(t, tm, listener) {
		if p.history == "1" || p.copy == "1" {
			t.Fatalf("unexpected history pane in the workbench: %+v", p)
		}
	}
	if err := comp.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	assertVeraRestored(t, tm, vera, listener, history)
}

// In VS Code, Vera has a window of her own: clicking her (session view) shows
// her with the review history list on her right, as in the CLI, instead of
// zooming her pane alone. Other agents keep their project window and zoom.
func TestVeraWorkbench_VSCodeSessionViewShowsVeraWithHerHistory(t *testing.T) {
	n, metas, panes := vscodeTestNavigation(t, 1)
	agent := metas[0]
	vera := "vibeflow_vera"
	if _, err := n.tmux.run("new-session", "-d", "-s", vera, "sleep 120"); err != nil {
		t.Fatal(err)
	}
	listener, err := n.tmux.paneID(vera)
	if err != nil {
		t.Fatal(err)
	}
	out, err := n.tmux.run(veraHistorySplitArgs(listener, agent.WorkingDir, veraWorkbenchHistoryCommand)...)
	if err != nil {
		t.Fatalf("split history: %v: %s", err, out)
	}
	history := strings.TrimSpace(out)
	if _, err := n.tmux.run("set-option", "-p", "-t", history, "@vibeflow_vera_history", "1"); err != nil {
		t.Fatal(err)
	}
	if err := recordVeraHistoryCommand(n.tmux, history, veraWorkbenchHistoryCommand); err != nil {
		t.Fatal(err)
	}
	if err := n.store.Add(SessionMeta{Name: "vera", TmuxSession: vera, Project: agent.Project, ProjectID: agent.ProjectID, Persona: "code_reviewer", WorkingDir: agent.WorkingDir, Vera: &veraBinding{ProjectID: agent.ProjectID, RepositoryLinkID: 7, GitProvider: "github"}}); err != nil {
		t.Fatal(err)
	}
	zoomed := func(pane string) string {
		out, _ := n.tmux.run("display-message", "-p", "-t", pane, "#{window_zoomed_flag}\t#{window_panes}\t#{window_name}")
		return strings.TrimSpace(out)
	}

	if err := n.open(vscodeNavigationRequest{Version: 1, View: "session", Session: vera}); err != nil {
		t.Fatal(err)
	}
	assertHistoryCopyBeside(t, n.tmux, listener)
	if got := zoomed(listener); got != "0\t2\tVera · "+agent.Project {
		t.Fatalf("Vera's session view (zoomed, panes, window) = %q, want her own unzoomed window with her history", got)
	}
	go n.serve()
	// Another agent of the same project keeps its own window and zoom.
	if res := vscodeTestCall(t, n, vscodeNavigationRequest{Version: 1, View: "session", Session: agent.TmuxSession}); !res.OK {
		t.Fatal(res.Error)
	}
	// Alone in its window, so tmux ignores the zoom; Vera is not in it.
	if got := zoomed(panes[agent.TmuxSession]); got != "0\t1\t"+agent.Project {
		t.Fatalf("agent session view (zoomed, panes, window) = %q, want its own project window", got)
	}
	// An agent launched later joins its project window, not Vera's.
	later := "vibeflow_later"
	if _, err := n.tmux.run("new-session", "-d", "-s", later, "sleep 120"); err != nil {
		t.Fatal(err)
	}
	laterPane, _ := n.tmux.paneID(later)
	if err := n.store.Add(SessionMeta{Name: "later", TmuxSession: later, Project: agent.Project, ProjectID: agent.ProjectID, WorkingDir: agent.WorkingDir}); err != nil {
		t.Fatal(err)
	}
	if res := vscodeTestCall(t, n, vscodeNavigationRequest{Version: 1, View: "project", Session: later}); !res.OK {
		t.Fatal(res.Error)
	}
	if got := zoomed(laterPane); got != "0\t2\t"+agent.Project {
		t.Fatalf("later agent's project view (zoomed, panes, window) = %q, want it beside the first agent", got)
	}
	assertHistoryCopyBeside(t, n.tmux, listener)
	if res := vscodeTestCall(t, n, vscodeNavigationRequest{Version: 1, View: "session", Session: vera}); !res.OK {
		t.Fatal(res.Error)
	}
	if got := zoomed(listener); got != "0\t2\tVera · "+agent.Project {
		t.Fatalf("Vera's session view after a later join = %q", got)
	}

	if err := n.restore(); err != nil {
		t.Fatal(err)
	}
	assertVeraRestored(t, n.tmux, vera, listener, history)
	panes[later] = laterPane
	for name, pane := range panes {
		if got, err := n.tmux.paneID(name); err != nil || got != pane {
			t.Fatalf("restore %s: %s != %s, %v", name, got, pane, err)
		}
	}
}

// A Vera launched while the VS Code workbench is open joins it in a window of
// her own, with her history beside her.
func TestVeraWorkbench_VSCodeVeraLaunchedLaterGetsHerHistory(t *testing.T) {
	n, metas, _ := vscodeTestNavigation(t, 1)
	agent := metas[0]
	if err := n.open(vscodeNavigationRequest{Version: 1, View: "session", Session: agent.TmuxSession}); err != nil {
		t.Fatal(err)
	}
	vera := "vibeflow_vera"
	if _, err := n.tmux.run("new-session", "-d", "-s", vera, "sleep 120"); err != nil {
		t.Fatal(err)
	}
	listener, _ := n.tmux.paneID(vera)
	out, err := n.tmux.run(veraHistorySplitArgs(listener, agent.WorkingDir, veraWorkbenchHistoryCommand)...)
	if err != nil {
		t.Fatalf("split history: %v: %s", err, out)
	}
	history := strings.TrimSpace(out)
	_, _ = n.tmux.run("set-option", "-p", "-t", history, "@vibeflow_vera_history", "1")
	if err := recordVeraHistoryCommand(n.tmux, history, veraWorkbenchHistoryCommand); err != nil {
		t.Fatal(err)
	}
	if err := n.store.Add(SessionMeta{Name: "vera", TmuxSession: vera, Project: agent.Project, ProjectID: agent.ProjectID, WorkingDir: agent.WorkingDir, Vera: &veraBinding{ProjectID: agent.ProjectID, RepositoryLinkID: 7, GitProvider: "github"}}); err != nil {
		t.Fatal(err)
	}
	go n.serve()
	if res := vscodeTestCall(t, n, vscodeNavigationRequest{Version: 1, View: "session", Session: vera}); !res.OK {
		t.Fatal(res.Error)
	}
	assertHistoryCopyBeside(t, n.tmux, listener)
	if got, _ := n.tmux.run("display-message", "-p", "-t", listener, "#{window_zoomed_flag}\t#{window_panes}\t#{window_name}"); strings.TrimSpace(got) != "0\t2\tVera · "+agent.Project {
		t.Fatalf("later Vera's session view = %q, want her own unzoomed window with her history", got)
	}
	if err := n.restore(); err != nil {
		t.Fatal(err)
	}
	assertVeraRestored(t, n.tmux, vera, listener, history)
}
