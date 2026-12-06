package vibeflowcli

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestKillAndDeleteResolveManagedSessionNames(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	for _, command := range []string{"kill", "delete"} {
		for _, form := range []string{"launch-id", "list-name", "tmux-name"} {
			t.Run(command+"/"+form, func(t *testing.T) {
				t.Chdir(t.TempDir())
				t.Setenv("VIBEFLOW_ROOT", t.TempDir())
				t.Setenv("VIBEFLOW_TOKEN", "")
				t.Setenv("VIBEFLOW_URL", "http://127.0.0.1:1")
				socket := fmt.Sprintf("vf-kill-%d", time.Now().UnixNano())
				tm := NewTmuxManager(socket)
				if _, err := tm.run("-f", "/dev/null", "new-session", "-d", "-s", "test-guard", "sleep 30"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = tm.run("kill-server") })
				cfg := DefaultConfig()
				cfg.TmuxSocket = socket
				cfg.DefaultProvider = "localtest"
				cfg.Providers["localtest"] = Provider{Binary: "/bin/sh", LaunchTemplate: "sleep 30"}
				if err := SaveConfig(cfg, ConfigPath()); err != nil {
					t.Fatal(err)
				}
				if err := launchCmd().Execute(); err != nil {
					t.Fatal(err)
				}
				rows, err := NewStore().List()
				if err != nil || len(rows) != 1 {
					t.Fatalf("launch metadata: %v / %v", rows, err)
				}
				meta := rows[0]
				neighbor := SessionMeta{Name: "unrelated", TmuxSession: "vibeflow_unrelated", WorkingDir: t.TempDir()}
				if err := NewStore().Add(neighbor); err != nil {
					t.Fatal(err)
				}
				if err := NewSessionCache().Add(neighbor); err != nil {
					t.Fatal(err)
				}
				name := meta.Name
				if form == "list-name" {
					name = strings.TrimPrefix(meta.TmuxSession, sessionPrefix)
				} else if form == "tmux-name" {
					name = meta.TmuxSession
				}
				cmd := killCmd()
				if command == "delete" {
					cmd = deleteCmd()
				}
				cmd.SetArgs([]string{name})
				if err := cmd.Execute(); err != nil {
					t.Fatal(err)
				}
				if tm.HasSession(meta.TmuxSession) {
					t.Fatal("managed session still running")
				}
				if rows, err := NewStore().List(); err != nil || len(rows) != 1 || rows[0].Name != neighbor.Name {
					t.Fatalf("unexpected session metadata: %v / %v", rows, err)
				}
				if rows, err := NewSessionCache().List(); err != nil || len(rows) != 1 || rows[0].Name != neighbor.Name {
					t.Fatalf("unexpected restart metadata: %v / %v", rows, err)
				}
			})
		}
	}
}

func TestKillManagedSessionRejectsAbbreviatedName(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := NewTmuxManager(fmt.Sprintf("vf-exact-kill-%d", time.Now().UnixNano()))
	const neighbor = "vibeflow_prefix-neighbor"
	if _, err := tm.run("-f", "/dev/null", "new-session", "-d", "-s", neighbor, "sleep 30"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = tm.run("kill-server") })
	store := NewStoreWithPath(t.TempDir() + "/sessions.json")
	cache := NewSessionCacheWithPath(t.TempDir() + "/session_cache.json")
	if err := killManagedSession("prefix", false, tm, store, cache, nil); err == nil {
		t.Fatal("abbreviated name accepted")
	}
	if !tm.HasSession(neighbor) {
		t.Fatal("unrelated session was killed")
	}
}
