package claudecodeadapter_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/hecatehq/acp-adapter-kit/commandbridge"
	adapterprocess "github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/acp-adapter-kit/runtimeacp"
	"github.com/hecatehq/claude-code-acp-adapter/claudecodeadapter"
)

func TestV2AuthStateIsCoarse(t *testing.T) {
	signedIn := false
	runner := commandbridge.RunnerFunc(func(_ context.Context, s adapterprocess.Spec) (adapterprocess.Result, error) {
		if s.Command != "claude" || s.Dir == "" || len(s.Env.Inherit) == 0 {
			t.Error("wrong provider boundary")
		}
		switch strings.Join(s.Args, " ") {
		case "/login":
			signedIn = true
		case "auth logout":
			signedIn = false
		case "auth status --json":
			if s.StdoutLimit != 16<<10 || s.StderrLimit != 16<<10 {
				t.Error("unbounded status")
			}
			if signedIn {
				return adapterprocess.Result{Stdout: []byte(`{"loggedIn":true,"email":"private-account"}`)}, nil
			}
			return adapterprocess.Result{Stdout: []byte(`{"loggedIn":false}`)}, &adapterprocess.ExitError{Code: 1}
		default:
			t.Error("unexpected provider invocation")
		}
		return adapterprocess.Result{Stdout: []byte("private-account")}, nil
	})
	c := acptest.NewLiveClient(t, claudecodeadapter.NewProtocolServerWithHostSession("test", runner, "", ""))
	init := c.Request("i", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "1"}}, time.Second)
	var hello struct {
		AuthMethods  []struct{ Type, MethodID string }
		Capabilities struct{ Auth struct{ Status *struct{} } }
	}
	init[len(init)-1].ResultInto(t, &hello)
	if hello.Capabilities.Auth.Status == nil || len(hello.AuthMethods) != 1 || hello.AuthMethods[0].Type != "agent" || hello.AuthMethods[0].MethodID != "agent-login" {
		t.Fatal("missing auth negotiation")
	}
	for _, step := range []struct{ method, want string }{
		{"auth/status", "unauthenticated"}, {"auth/login", "authenticated"}, {"auth/logout", "unauthenticated"},
	} {
		params := map[string]string{}
		if step.method == "auth/login" {
			params["methodId"] = "agent-login"
		}
		results := c.Request(step.method, step.method, params, time.Second)
		state := ""
		for _, r := range results {
			if r.Error != nil {
				t.Fatal(r.Error)
			}
			raw, _ := json.Marshal(r)
			if strings.Contains(string(raw), "private-account") {
				t.Fatal("status disclosed provider output")
			}
			var p struct{ State string }
			if r.Method == "auth/status_update" {
				_ = json.Unmarshal(r.Params, &p)
			} else if step.method == "auth/status" && r.Method == "" {
				r.ResultInto(t, &p)
			}
			if p.State != "" {
				state = p.State
			}
		}
		if state != step.want {
			t.Fatalf("%s = %q", step.method, state)
		}
	}
	parse := claudecodeadapter.CommandSpec().ParseAuthStatus
	for _, r := range []adapterprocess.Result{
		{Stdout: []byte(`{"loggedIn":true,"email":"private-account"}`), StdoutTruncated: true}, {Stdout: []byte(`{"loggedIn":true,"email":"private-account"}`), StderrTruncated: true}, {Stdout: []byte("unexpected output")},
	} {
		if parse(r, nil) != "unknown" {
			t.Fatal("trusted incomplete status")
		}
	}
	if parse(adapterprocess.Result{Stdout: []byte(`{"loggedIn":false}`)}, context.Canceled) != "unknown" {
		t.Fatal("treated cancellation as sign-out")
	}
}

func TestV2InstructionsAndProviderEvents(t *testing.T) {
	cwd, root := t.TempDir(), t.TempDir()
	captured := make(chan []string, 1)
	runner := commandbridge.RunnerFunc(func(_ context.Context, s adapterprocess.Spec) (adapterprocess.Result, error) {
		captured <- s.Args
		return adapterprocess.Result{Stdout: []byte(`{"type":"assistant","message":{"content":[{"type":"thinking","id":"r","thinking":"checking"},{"type":"tool_use","id":"tool","name":"TodoWrite","input":{"todos":[{"content":"Build fixture","status":"in_progress"}]}},{"type":"text","text":"answer"}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool","content":"ok"}]}}
{"type":"result","usage":{"input_tokens":10,"output_tokens":5},"modelUsage":{"m":{"contextWindow":100}}}
`)}, nil
	})
	client := acptest.NewLiveClient(t, claudecodeadapter.NewProtocolServerWithHostSession("test", runner, "", ""))
	client.Request("i", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "test", "version": "1"}}, time.Second)
	system := map[string]any{"mode": "append", "content": []any{map[string]string{"type": "text", "text": "private instructions"}}}
	setup := map[string]any{"cwd": cwd, "additionalDirectories": []string{root}, "systemPrompt": system}
	r := client.Request("n", "session/new", setup, time.Second)
	var s struct {
		SessionID         string
		AvailableCommands []struct {
			Type, Name string
			Input      struct{ Type string }
		}
	}
	r[len(r)-1].ResultInto(t, &s)
	if s.SessionID == "" {
		t.Fatal("missing session")
	}

	r = client.Request("prompt", "session/prompt", map[string]any{"sessionId": s.SessionID, "prompt": []any{map[string]string{"type": "text", "text": "--flag-shaped-text"}}}, time.Second)
	if e := r[len(r)-1].Error; e != nil {
		t.Fatal(e)
	}
	select {
	case args := <-captured:
		if !slices.Contains(args, root) || !slices.Contains(args, "--append-system-prompt") || !slices.Contains(args, "private instructions") || !slices.Equal(args[len(args)-2:], []string{"--", "--flag-shaped-text"}) {
			t.Fatal("missing root, system prompt or argument delimiter")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no provider invocation")
	}
	var events strings.Builder
	idle := false
	for deadline := time.Now().Add(2 * time.Second); !idle && time.Now().Before(deadline); {
		for _, p := range r {
			if p.Error != nil {
				t.Fatal(p.Error)
			}
			events.Write(p.Params)
			if strings.Contains(string(p.Params), `"state":"idle"`) {
				idle = true
			}
		}
		if !idle {
			time.Sleep(time.Millisecond)
			r = client.Request("sync", "session/list", map[string]any{}, time.Second)
		}
	}
	if !idle {
		t.Fatal("no idle state")
	}
	for _, want := range []string{"agent_thought_chunk", "checking", "plan_update", "Build fixture", "in_progress", "agent_message_chunk", "answer", `"used":15`, `"size":100`, `"stopReason":"end_turn"`} {
		if !strings.Contains(events.String(), want) {
			t.Fatalf("missing %q in %s", want, events.String())
		}
	}
	history := client.Request("replay", "session/resume", map[string]any{"sessionId": s.SessionID, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}}, time.Second)
	wire, _ := json.Marshal(history)
	if strings.Contains(string(wire), "private instructions") || strings.Contains(string(wire), "Create fixture") || !strings.Contains(string(wire), "Build fixture") {
		t.Fatal("replay did not preserve the latest public plan")
	}
}

func TestV2SystemPromptModes(t *testing.T) {
	session := commandbridge.Session{CWD: t.TempDir(), ID: testClaudeSessionID, SystemPromptMode: "override", SystemPrompt: "one instruction"}
	p := runtimeacp.PromptParams{Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello"}}}
	spec, err := claudecodeadapter.PromptCommand(session, p)
	if err != nil || !slices.Contains(spec.Args, "--system-prompt") || slices.Contains(spec.Args, "--append-system-prompt") {
		t.Fatal("wrong override mode")
	}
	session.SystemPromptMode = "unknown"
	if _, err := claudecodeadapter.PromptCommand(session, p); err == nil {
		t.Fatal("unsupported mode")
	}
}
