package claudecodeadapter_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/hecatehq/acp-adapter-kit/commandbridge"
	"github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/claude-code-acp-adapter/claudecodeadapter"
)

func isolateBindings(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "AppData", "USERPROFILE"} {
		t.Setenv(k, home)
	}
}

func openV2(t *testing.T, server *acp.Server) *acptest.LiveClient {
	t.Helper()
	c := acptest.NewLiveClient(t, server)
	r := c.Request("i", "initialize", map[string]any{
		"protocolVersion": 2, "info": map[string]string{"name": "test", "version": "1"},
	}, time.Second)
	if err := r[len(r)-1].Error; err != nil {
		t.Fatal(err)
	}
	return c
}

func checkV2Error(t *testing.T, c *acptest.LiveClient, method string, params any, code int) {
	t.Helper()
	r := c.Request("bad", method, params, time.Second)
	if err := r[len(r)-1].Error; err == nil || err.Code != code {
		t.Fatalf("%s error %v, want %d", method, err, code)
	}
}

func runV2Turn(t *testing.T, c *acptest.LiveClient, id string) {
	t.Helper()
	r := c.Request("prompt", "session/prompt", map[string]any{
		"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "fixture"}},
	}, time.Second)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		for _, u := range r {
			if u.Error != nil {
				t.Fatal(u.Error)
			}
			var p struct {
				Update struct{ State, StopReason string }
			}
			if json.Unmarshal(u.Params, &p) == nil && p.Update.State == "idle" && p.Update.StopReason != "" {
				if p.Update.StopReason != "end_turn" {
					t.Fatalf("stop %s", p.Update.StopReason)
				}
				return
			}
		}
		time.Sleep(time.Millisecond)
		r = c.Request("list", "session/list", map[string]any{}, time.Second)
	}
	t.Fatal("no final idle state")
}

func TestV2RestoreNativeIDAfterAdapterRestart(t *testing.T) {
	isolateBindings(t)
	cwd := t.TempDir()
	commands := make(chan []string, 4)
	runner := commandbridge.RunnerFunc(func(_ context.Context, s process.Spec) (process.Result, error) {
		commands <- s.Args
		return process.Result{Stdout: []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"fixture answer"}]}}` + "\n")}, nil
	})
	newPeer := func() *acptest.LiveClient {
		return openV2(t, claudecodeadapter.NewProtocolServerWithRunner("test", runner))
	}
	first := newPeer()
	r := first.Request("n", "session/new", map[string]any{
		"cwd": cwd,
		"systemPrompt": map[string]any{
			"mode":    "append",
			"content": []any{map[string]string{"type": "text", "text": "secret instruction"}},
		},
		"mcpServers": []any{map[string]any{
			"type": "http", "name": "fixture", "url": "https://example.test/mcp",
			"headers": []any{map[string]string{"name": "Authorization", "value": "secret token"}},
		}},
	}, time.Second)
	var created struct{ SessionID string }
	r[len(r)-1].ResultInto(t, &created)
	id := created.SessionID
	if !uuidPattern.MatchString(id) {
		t.Fatal("ACP ID must be the native UUID")
	}
	runV2Turn(t, first, id)
	if args := strings.Join(<-commands, " "); !strings.Contains(args, "--session-id "+id) ||
		strings.Contains(args, "--resume") || !strings.Contains(args, "secret token") || !strings.Contains(args, "secret instruction") {
		t.Fatalf("initial args %s", args)
	}
	first.Request("close", "session/close", map[string]string{"sessionId": id}, time.Second)

	profile := os.Getenv("CLAUDE_CONFIG_DIR")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	checkV2Error(t, newPeer(), "session/resume", map[string]string{"sessionId": id, "cwd": cwd}, -32002)
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	second := newPeer()
	for _, wrong := range []string{"", "_unknown", "../session", testClaudeSessionID, strings.ToUpper(id)} {
		if wrong != id {
			checkV2Error(t, second, "session/resume", map[string]string{"sessionId": wrong, "cwd": cwd}, -32002)
		}
	}
	checkV2Error(t, second, "session/resume", map[string]string{"sessionId": id, "cwd": t.TempDir()}, -32002)
	args := map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}}
	r = second.Request("r", "session/resume", args, time.Second)
	replayed := false
	for _, u := range r {
		if u.Error != nil {
			t.Fatal(u.Error)
		}
		if strings.Contains(string(u.Params), "fixture") || strings.Contains(string(u.Params), "secret") {
			t.Fatal("history crossed process boundary")
		}
		if strings.Contains(string(u.Params), "replay_complete") {
			replayed = true
		}
	}
	if !replayed {
		t.Fatal("missing replay boundary")
	}
	runV2Turn(t, second, id)
	if args := strings.Join(<-commands, " "); !strings.Contains(args, "--resume "+id) ||
		strings.Contains(args, "--session-id") || strings.Contains(args, "--mcp-config") ||
		strings.Contains(args, "secret") || strings.Contains(args, "fixture answer") {
		t.Fatalf("resumed args %s", args)
	}
	r = second.Request("d", "session/delete", map[string]string{"sessionId": id}, time.Second)
	if r[len(r)-1].Error != nil {
		t.Fatal(r[len(r)-1].Error)
	}
	checkV2Error(t, newPeer(), "session/resume", args, -32002)
	if len(commands) != 0 {
		t.Fatal("restore or deletion launched a provider")
	}
}

func markerDir(t *testing.T) string {
	t.Helper()
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, claudecodeadapter.Name)
}

func TestV2HostBindsOnlyAuthorizedSessionWithoutWritingMarkers(t *testing.T) {
	isolateBindings(t)
	cwd := t.TempDir()
	runner := commandbridge.RunnerFunc(func(_ context.Context, s process.Spec) (process.Result, error) {
		if !strings.Contains(strings.Join(s.Args, " "), "--resume "+testClaudeSessionID) {
			t.Error("wrong resume command")
		}
		return process.Result{Stdout: []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}` + "\n")}, nil
	})
	params := map[string]string{"sessionId": testClaudeSessionID, "cwd": cwd}
	for _, binding := range []struct{ id, cwd string }{{"", cwd}, {testClaudeSessionID, t.TempDir()}, {"invalid", cwd}} {
		c := openV2(t, claudecodeadapter.NewProtocolServerWithHostSession("test", runner, binding.id, binding.cwd))
		checkV2Error(t, c, "session/resume", params, -32002)
	}
	c := openV2(t, claudecodeadapter.NewProtocolServerWithHostSession("test", runner, testClaudeSessionID, cwd))
	r := c.Request("resume", "session/resume", params, time.Second)
	if err := r[len(r)-1].Error; err != nil {
		t.Fatal(err)
	}
	runV2Turn(t, c, testClaudeSessionID)
	c.Request("delete", "session/delete", params, time.Second)
	checkV2Error(t, c, "session/resume", params, -32002)
	r = c.Request("new", "session/new", map[string]string{"cwd": cwd}, time.Second)
	var created struct{ SessionID string }
	r[len(r)-1].ResultInto(t, &created)
	if !uuidPattern.MatchString(created.SessionID) || created.SessionID == testClaudeSessionID {
		t.Fatal("missing fresh native UUID")
	}
	if _, err := os.Stat(markerDir(t)); !os.IsNotExist(err) {
		t.Fatal("host-owned sessions touched marker store")
	}
}

func TestV2PrivateMarkersFailClosed(t *testing.T) {
	isolateBindings(t)
	cwd := t.TempDir()
	store := claudecodeadapter.CommandSpec().V2Bindings
	id, err := store.Create(cwd)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(markerDir(t))
	if err != nil || len(entries) != 1 || strings.Contains(entries[0].Name(), id) {
		t.Fatalf("marker name or count %v, %v", entries, err)
	}
	path := filepath.Join(markerDir(t), entries[0].Name())
	got, err := os.ReadFile(path)
	digest := sha256.Sum256([]byte(cwd))
	if err != nil || string(got) != string(digest[:]) || !store.CanResume(id, cwd) {
		t.Fatal("expected only a workspace digest")
	}
	if err := os.WriteFile(path, append(got, 'x'), 0600); err != nil {
		t.Fatal(err)
	}
	if store.CanResume(id, cwd) {
		t.Fatal("oversized marker trusted")
	}
	if err := store.Forget(id); err != nil {
		t.Fatal(err)
	}
	if err := store.Forget(id); err != nil {
		t.Fatalf("forget not idempotent: %v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, got, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if store.CanResume(id, cwd) || store.Forget(id) == nil {
		t.Fatal("symlink trusted")
	}
	if err := os.Chmod(markerDir(t), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(cwd); err == nil {
		t.Fatal("non-private marker directory trusted")
	}
}
