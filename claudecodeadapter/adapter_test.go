package claudecodeadapter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/hecatehq/acp-adapter-kit/adaptertest"
	"github.com/hecatehq/acp-adapter-kit/commandbridge"
	adapterprocess "github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/acp-adapter-kit/runtimeacp"
	"github.com/hecatehq/claude-code-acp-adapter/claudecodeadapter"
)

const testClaudeSessionID = "550e8400-e29b-41d4-a716-446655440000"

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func TestInfoPinsClaudeCapabilities(t *testing.T) {
	info := claudecodeadapter.Info("1.2.3")

	if info.Name != claudecodeadapter.Name || info.Title != claudecodeadapter.Title || info.Version != "1.2.3" {
		t.Fatalf("info = %#v, want Claude Code adapter metadata", info)
	}
	if info.Capabilities.Images ||
		info.Capabilities.EmbeddedContext ||
		!info.Capabilities.MCPHTTP ||
		!info.Capabilities.MCPSSE ||
		!info.Capabilities.LoadSession ||
		!info.Capabilities.SessionList ||
		!info.Capabilities.SessionResume ||
		!info.Capabilities.SessionClose ||
		!info.Capabilities.SessionDelete ||
		!info.Capabilities.AdditionalDirectories {
		t.Fatalf("capabilities = %#v, want Claude Code stable ACP surface", info.Capabilities)
	}
	if newTestServer("1.2.3") == nil {
		t.Fatal("NewServer returned nil")
	}
	if len(claudecodeadapter.Options()) == 0 {
		t.Fatal("Options returned no ACP handlers")
	}
}

func TestInitializeAdvertisesLoadSession(t *testing.T) {
	adaptertest.AssertInitializeContract(t, newTestServer("test"), adaptertest.InitializeContract{
		Name:                  claudecodeadapter.Name,
		Title:                 claudecodeadapter.Title,
		Version:               "test",
		Images:                false,
		EmbeddedContext:       false,
		MCPHTTP:               true,
		MCPSSE:                true,
		LoadSession:           true,
		SessionList:           true,
		SessionResume:         true,
		SessionClose:          true,
		SessionDelete:         true,
		AdditionalDirectories: true,
		Logout:                true,
		AuthMethodIDs:         []string{"agent-login"},
	})
}

func TestNewServerExposesHecateControls(t *testing.T) {
	adaptertest.AssertSessionBootstrapContract(t, newTestServer("test"), adaptertest.SessionBootstrapContract{
		CWD: t.TempDir(),
		ConfigOptions: []adaptertest.ConfigOptionContract{
			{ID: "model", Category: "model", CurrentValue: "__default__"},
			{ID: "effort", Category: "thought_level", CurrentValue: "__default__"},
			{ID: "permission_mode", Category: "permission", CurrentValue: "dontAsk"},
		},
		AvailableCommands: nil,
	})
}

func TestNewServerCreatesUUIDSessionID(t *testing.T) {
	client := acptest.NewClient(t, newTestServer("test"))
	responses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "session/new",
		"params":  map[string]any{"cwd": t.TempDir()},
	})
	if len(responses) != 1 {
		t.Fatalf("responses = %#v, want session response", responses)
	}
	created := responses[0]

	var session struct {
		SessionID string `json:"sessionId"`
	}
	created.ResultInto(t, &session)
	if !uuidPattern.MatchString(session.SessionID) {
		t.Fatalf("session id = %q, want UUID", session.SessionID)
	}
}

func TestNewServerCloseSessionFreesCommandBridgeState(t *testing.T) {
	client := acptest.NewClient(t, newTestServer("test"))
	responses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "session/new",
		"params":  map[string]any{"cwd": t.TempDir()},
	})
	if len(responses) != 1 {
		t.Fatalf("responses = %#v, want session response", responses)
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	responses[0].ResultInto(t, &created)

	closeResp := client.Request("session/close", map[string]any{"sessionId": created.SessionID})
	var closeResult map[string]any
	closeResp.ResultInto(t, &closeResult)

	listResp := client.Request("session/list", map[string]any{})
	var list struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
		} `json:"sessions"`
	}
	listResp.ResultInto(t, &list)
	if len(list.Sessions) != 0 {
		t.Fatalf("sessions after close = %#v, want closed session removed", list.Sessions)
	}

	promptResp := client.Request("session/prompt", map[string]any{
		"sessionId": created.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "after close"}},
	})
	if promptResp.Error == nil || promptResp.Error.Code != -32001 || promptResp.Error.Message != "session not found" {
		t.Fatalf("prompt after close error = %#v, want session not found", promptResp.Error)
	}
}

func TestNewServerLoadsKnownClaudeSessionIDAfterRestart(t *testing.T) {
	client := acptest.NewClient(t, newTestServer("test"))

	responses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "session/load",
		"params": map[string]any{
			"sessionId": testClaudeSessionID,
			"cwd":       t.TempDir(),
		},
	})
	if len(responses) != 1 {
		t.Fatalf("responses = %#v, want load response", responses)
	}
	loaded := responses[0]
	var loadResult struct {
		ConfigOptions []struct {
			ID           string `json:"id"`
			CurrentValue string `json:"currentValue"`
		} `json:"configOptions"`
	}
	loaded.ResultInto(t, &loadResult)
	if len(loadResult.ConfigOptions) != 3 {
		t.Fatalf("config options = %#v, want Claude selectors for adopted session", loadResult.ConfigOptions)
	}

	listed := client.Request("session/list", map[string]any{})
	var listResult struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
		} `json:"sessions"`
	}
	listed.ResultInto(t, &listResult)
	if len(listResult.Sessions) != 1 || listResult.Sessions[0].SessionID != testClaudeSessionID {
		t.Fatalf("listed sessions = %#v, want adopted Claude session id", listResult.Sessions)
	}
}

func TestNewServerClassifiesMissingClaudeConversationAfterRestart(t *testing.T) {
	argLog := filepath.Join(t.TempDir(), "claude-args.log")
	missingResult := fmt.Sprintf(`{"type":"result","subtype":"error_during_execution","duration_ms":0,"duration_api_ms":0,"is_error":true,"num_turns":0,"stop_reason":null,"session_id":"550e8400-e29b-41d4-a716-446655440002","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":0},"inference_geo":"","iterations":[],"speed":"standard"},"modelUsage":{},"permission_denials":[],"uuid":"550e8400-e29b-41d4-a716-446655440003","errors":["No conversation found with session ID: %s"]}`, testClaudeSessionID)
	installFakeCommand(t, "claude", `
printf '%s\037' "$*" >> '`+argLog+`'
case "$*" in
  *"--resume `+testClaudeSessionID+`"*)
    printf '%s\n' '`+missingResult+`'
    echo "No conversation found with session ID: `+testClaudeSessionID+`" >&2
    exit 1
    ;;
  *)
    echo "unexpected command: $*" >&2
    exit 64
    ;;
esac
`)
	client := acptest.NewClient(t, newTestServer("test"))
	client.Request("initialize", map[string]any{})
	client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/load",
		"params": map[string]any{
			"sessionId": testClaudeSessionID,
			"cwd":       t.TempDir(),
		},
	})

	responses := client.Send(promptRequest(3, testClaudeSessionID, "retry after restart"))
	assertMissingClaudeSessionLifecycle(t, responses, testClaudeSessionID)

	raw, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("read arg log: %v", err)
	}
	invocations := strings.Split(strings.TrimSuffix(string(raw), "\x1f"), "\x1f")
	if len(invocations) != 1 || !strings.Contains(invocations[0], "--resume "+testClaudeSessionID) || strings.Contains(invocations[0], "--session-id "+testClaudeSessionID) {
		t.Fatalf("arg log = %q, want exactly one resume attempt and no adapter retry", raw)
	}
}

func assertMissingClaudeSessionLifecycle(t testing.TB, responses []acptest.Response, sessionID string) {
	t.Helper()
	var start *sessionUpdate
	var finish *sessionUpdate
	var promptErr *acp.RPCError
	for _, response := range responses {
		switch {
		case response.Method == "session/update":
			update := decodeSessionUpdate(t, response)
			if update.SessionID != sessionID {
				// Command discovery is asynchronous and another active session may
				// publish its provider-owned catalog while this prompt is running.
				continue
			}
			switch update.Update.SessionUpdate {
			case "available_commands_update":
				// A catalog is a side-channel notification, not part of the
				// missing-native prompt lifecycle.
				continue
			case "tool_call":
				if start != nil {
					t.Fatalf("missing-session responses contain multiple wrapper starts: %#v", responses)
				}
				copy := update
				start = &copy
			case "tool_call_update":
				if finish != nil {
					t.Fatalf("missing-session responses contain multiple wrapper finishes: %#v", responses)
				}
				copy := update
				finish = &copy
			default:
				t.Fatalf("missing-session update = %#v, want wrapper lifecycle or command catalog", update)
			}
		case response.Error != nil:
			if promptErr != nil {
				t.Fatalf("missing-session responses contain multiple prompt errors: %#v", responses)
			}
			promptErr = response.Error
		default:
			t.Fatalf("missing-session response = %#v, want wrapper lifecycle update or prompt error", response)
		}
	}
	if start == nil || finish == nil || promptErr == nil {
		t.Fatalf("missing-session responses = %#v, want wrapper start, wrapper failure, and prompt error", responses)
	}
	if start.SessionID != sessionID ||
		!strings.HasPrefix(start.Update.ToolCallID, "prompt-command-") ||
		start.Update.Title != "Run claude" ||
		start.Update.Kind != "execute" ||
		start.Update.Status != "in_progress" {
		t.Fatalf("missing-session wrapper start = %#v, want exact command start", start)
	}
	if finish.SessionID != sessionID ||
		finish.Update.ToolCallID != start.Update.ToolCallID ||
		finish.Update.Title != "Run claude" ||
		finish.Update.Kind != "execute" ||
		finish.Update.Status != "failed" {
		t.Fatalf("missing-session wrapper finish = %#v, want matching failed command", finish)
	}
	if promptErr.Code != -32000 || promptErr.Message != "prompt command failed" {
		t.Fatalf("missing-session prompt error = %#v, want -32000 prompt command failed", promptErr)
	}
	errorData, err := json.Marshal(promptErr.Data)
	if err != nil {
		t.Fatalf("marshal missing-session error data: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(errorData, &fields); err != nil {
		t.Fatalf("decode missing-session error data: %v", err)
	}
	var errorKind string
	if err := json.Unmarshal(fields["errorKind"], &errorKind); err != nil || errorKind != "native_session_missing" {
		t.Fatalf("missing-session top-level errorKind = %q (error %v) in %s, want native_session_missing", errorKind, err, errorData)
	}
}

func TestNewServerMatchesPortableUpstreamParity(t *testing.T) {
	adaptertest.AssertUpstreamParityContract(t, newTestServer("test"), adaptertest.UpstreamParityContract{
		CWD:                          t.TempDir(),
		AuthMethodID:                 "agent-login",
		AllowDynamicCommandDiscovery: true,
		ConfigChange: adaptertest.ConfigChangeContract{
			ID:    "model",
			Value: "sonnet",
		},
		LoadUnknownSession: adaptertest.LoadUnknownSessionContract{
			SessionID: "550e8400-e29b-41d4-a716-446655440001",
			CWD:       t.TempDir(),
			Allowed:   true,
		},
	})
}

func TestCommandSpecUsesLiveCommandDiscovery(t *testing.T) {
	spec := claudecodeadapter.CommandSpec()
	if spec.DiscoverCommands == nil {
		t.Fatal("DiscoverCommands is nil")
	}
	if spec.Commands != nil {
		t.Fatalf("Commands = %#v, want no hard-coded bootstrap catalog", spec.Commands)
	}
	if spec.CommandDiscoveryTimeout != 3*time.Second {
		t.Fatalf("CommandDiscoveryTimeout = %s, want bounded 3s probe", spec.CommandDiscoveryTimeout)
	}
	if commands := claudecodeadapter.AvailableCommands(); commands != nil {
		t.Fatalf("deprecated AvailableCommands = %#v, want no non-authoritative bootstrap catalog", commands)
	}
}

func TestNewCLISpecExposesLibraryContract(t *testing.T) {
	spec := claudecodeadapter.NewCLISpec("2.0.0", nil, nil, nil)

	if spec.Info.Name != claudecodeadapter.Name || spec.Info.Version != "2.0.0" {
		t.Fatalf("spec.Info = %#v", spec.Info)
	}
	if spec.Command == nil ||
		spec.Command.BuildPrompt == nil ||
		spec.Command.BuildAuthenticate == nil ||
		spec.Command.BuildLogout == nil ||
		spec.Command.NewStreamParser == nil ||
		spec.Command.NewID == nil ||
		!spec.Command.LoadUnknownSessions ||
		len(spec.Command.AuthMethods) != 1 ||
		len(spec.Command.Options) != 3 ||
		spec.Command.DiscoverCommands == nil ||
		spec.Command.Commands != nil ||
		!spec.Command.IncludeTranscript {
		t.Fatalf("command spec = %#v, want command-backed bridge with live command discovery", spec.Command)
	}
	if spec.Command.AuthMethods[0].ID != "agent-login" || spec.Command.AuthMethods[0].Name != "Claude Code login" {
		t.Fatalf("auth methods = %#v, want Claude Code login", spec.Command.AuthMethods)
	}
	if id := spec.Command.NewID(); !uuidPattern.MatchString(id) {
		t.Fatalf("generated session id = %q, want UUID", id)
	}
	if spec.Doctor == nil || spec.Doctor.Binary != "claude" {
		t.Fatalf("doctor spec = %#v, want claude doctor", spec.Doctor)
	}
	wantEnv := []string{"PATH", "HOME", "USER", "LOGNAME", "XDG_CONFIG_HOME", "TMPDIR", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "CLAUDE_CONFIG_DIR"}
	if !reflect.DeepEqual(spec.Runtime.InheritEnv, wantEnv) || !reflect.DeepEqual(claudecodeadapter.RuntimeEnv(), wantEnv) {
		t.Fatalf("runtime env = %#v / %#v, want %#v", spec.Runtime.InheritEnv, claudecodeadapter.RuntimeEnv(), wantEnv)
	}
}

func TestPromptCommandUsesNativeClaudeCLIOnly(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello claude"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	assertNoPackageRunnerCommand(t, got.Command)
	if got.Command != "claude" {
		t.Fatalf("process command = %q, want native claude CLI", got.Command)
	}
	if !reflect.DeepEqual(got.Env.Inherit, claudecodeadapter.RuntimeEnv()) {
		t.Fatalf("process env = %#v, want runtime env allowlist", got.Env)
	}

	spec := claudecodeadapter.NewCLISpec("2.0.0", nil, nil, nil)
	if spec.Doctor == nil {
		t.Fatal("doctor spec is nil")
	}
	assertNoPackageRunnerCommand(t, spec.Doctor.Binary)
	if spec.Doctor.Binary != "claude" {
		t.Fatalf("doctor binary = %q, want native claude CLI", spec.Doctor.Binary)
	}
}

func TestLogoutCommandUsesNativeClaudeCLIOnly(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	got, err := claudecodeadapter.LogoutCommand()
	if err != nil {
		t.Fatalf("LogoutCommand: %v", err)
	}
	assertNoPackageRunnerCommand(t, got.Command)
	if got.Command != "claude" || got.Dir != cwd || !reflect.DeepEqual(got.Args, []string{"auth", "logout"}) {
		t.Fatalf("process spec = %#v, want claude auth logout", got)
	}
	if !reflect.DeepEqual(got.Env.Inherit, claudecodeadapter.RuntimeEnv()) {
		t.Fatalf("process env = %#v, want runtime env allowlist", got.Env)
	}
}

func TestAuthenticateCommandUsesNativeClaudeCLIOnly(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	got, err := claudecodeadapter.AuthenticateCommand("agent-login")
	if err != nil {
		t.Fatalf("AuthenticateCommand: %v", err)
	}
	assertNoPackageRunnerCommand(t, got.Command)
	if got.Command != "claude" || got.Dir != cwd || !reflect.DeepEqual(got.Args, []string{"/login"}) {
		t.Fatalf("process spec = %#v, want claude /login", got)
	}
	if !reflect.DeepEqual(got.Env.Inherit, claudecodeadapter.RuntimeEnv()) {
		t.Fatalf("process env = %#v, want runtime env allowlist", got.Env)
	}
	if _, err := claudecodeadapter.AuthenticateCommand("browser-login"); err == nil || !strings.Contains(err.Error(), "unsupported auth method") {
		t.Fatalf("AuthenticateCommand unsupported error = %v, want unsupported auth method", err)
	}
}

func TestPromptCommandBuildsClaudePrint(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:                    testClaudeSessionID,
		CWD:                   "/work",
		AdditionalDirectories: []string{"/extra", ""},
		Config: map[string]string{
			"model":           "sonnet",
			"effort":          "high",
			"permission_mode": "plan",
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello claude"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	wantArgs := []string{
		"--print",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--session-id", testClaudeSessionID,
		"--permission-mode", "plan",
		"--add-dir", "/extra",
		"--model", "sonnet",
		"--effort", "high",
		"--",
		"hello claude",
	}
	if got.Command != "claude" || got.Dir != "/work" || !reflect.DeepEqual(got.Args, wantArgs) {
		t.Fatalf("process spec = %#v, want claude args %#v", got, wantArgs)
	}
}

func TestPromptCommandAlwaysDelimitsOptionShapedPrompt(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
	}, runtimeacp.PromptParams{Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "--version"}}})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	if got.Args[len(got.Args)-2] != "--" || got.Args[len(got.Args)-1] != "--version" {
		t.Fatalf("args = %#v, want option delimiter before prompt", got.Args)
	}
}

func TestPromptCommandResumesEstablishedClaudeSession(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:          testClaudeSessionID,
		CWD:         "/work",
		PromptCount: 1,
		Config: map[string]string{
			"permission_mode": "dontAsk",
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello again"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	wantArgs := []string{
		"--print",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--resume", testClaudeSessionID,
		"--permission-mode", "dontAsk",
		"--",
		"hello again",
	}
	if got.Command != "claude" || got.Dir != "/work" || !reflect.DeepEqual(got.Args, wantArgs) {
		t.Fatalf("process spec = %#v, want claude args %#v", got, wantArgs)
	}
}

func TestPromptCommandResumesAdoptedClaudeSession(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:      testClaudeSessionID,
		CWD:     "/work",
		Adopted: true,
		Config: map[string]string{
			"permission_mode": "dontAsk",
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "loaded session prompt"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	if indexOfArg(got.Args, "--resume") < 0 {
		t.Fatalf("args = %#v, want --resume for adopted session", got.Args)
	}
	if indexOfArg(got.Args, "--session-id") >= 0 {
		t.Fatalf("args = %#v, did not expect --session-id for adopted session", got.Args)
	}
}

func TestConfigOptionsExposeClaudeBypassPermissionsMode(t *testing.T) {
	options := claudecodeadapter.ConfigOptions()
	for _, option := range options {
		if option.ID != "permission_mode" {
			continue
		}
		for _, value := range option.Options {
			if value.Value == "bypassPermissions" {
				return
			}
		}
		t.Fatalf("permission_mode values = %#v, want bypassPermissions", option.Options)
	}
	t.Fatal("permission_mode config option not found")
}

func TestPromptCommandBuildsClaudeInitAsPrint(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
		Config: map[string]string{
			"model":           "sonnet",
			"effort":          "high",
			"permission_mode": "plan",
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "/init focus on repo guidance"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	wantArgs := []string{
		"--print",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--session-id", testClaudeSessionID,
		"--permission-mode", "plan",
		"--model", "sonnet",
		"--effort", "high",
		"--",
		"/init focus on repo guidance",
	}
	if got.Command != "claude" || got.Dir != "/work" || !reflect.DeepEqual(got.Args, wantArgs) {
		t.Fatalf("process spec = %#v, want claude args %#v", got, wantArgs)
	}
}

func TestPromptCommandBuildsClaudeReviewCommandAsPrint(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
		Config: map[string]string{
			"permission_mode": "dontAsk",
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "/security-review focus on auth changes"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	wantArgs := []string{
		"--print",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--session-id", testClaudeSessionID,
		"--permission-mode", "dontAsk",
		"--",
		"/security-review focus on auth changes",
	}
	if got.Command != "claude" || got.Dir != "/work" || !reflect.DeepEqual(got.Args, wantArgs) {
		t.Fatalf("process spec = %#v, want claude args %#v", got, wantArgs)
	}
}

func TestPromptCommandBuildsClaudeBypassPermissionsMode(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
		Config: map[string]string{
			"permission_mode": "bypassPermissions",
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "use full access"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	wantArgs := []string{
		"--print",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--session-id", testClaudeSessionID,
		"--permission-mode", "bypassPermissions",
		"--",
		"use full access",
	}
	if got.Command != "claude" || got.Dir != "/work" || !reflect.DeepEqual(got.Args, wantArgs) {
		t.Fatalf("process spec = %#v, want claude args %#v", got, wantArgs)
	}
}

func TestPromptCommandBuildsClaudePrintWithMCPServers(t *testing.T) {
	got, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
		MCPServers: []runtimeacp.MCPServer{
			{
				Name:    "filesystem",
				Command: "uvx",
				Args:    []string{"mcp-server-filesystem", "/work"},
				Env: []runtimeacp.EnvVariable{{
					Name:  "MCP_TOKEN",
					Value: "secret",
				}},
			},
			{
				Type: "http",
				Name: "docs",
				URL:  "https://docs.example/mcp",
				Headers: []runtimeacp.HTTPHeader{{
					Name:  "Authorization",
					Value: "Bearer token",
				}},
			},
		},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello claude"}},
	})
	if err != nil {
		t.Fatalf("PromptCommand: %v", err)
	}
	idx := indexOfArg(got.Args, "--mcp-config")
	if idx < 1 || got.Args[idx-1] != "--strict-mcp-config" {
		t.Fatalf("args = %#v, want strict mcp config before --mcp-config", got.Args)
	}
	if idx+2 >= len(got.Args) || got.Args[idx+2] != "--" {
		t.Fatalf("args = %#v, want -- delimiter after mcp config", got.Args)
	}
	if got.Args[len(got.Args)-1] != "hello claude" {
		t.Fatalf("last arg = %q, want prompt", got.Args[len(got.Args)-1])
	}
	var config struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(got.Args[idx+1]), &config); err != nil {
		t.Fatalf("decode mcp config %q: %v", got.Args[idx+1], err)
	}
	if fs := config.MCPServers["filesystem"]; fs.Command != "uvx" || len(fs.Args) != 2 || fs.Args[0] != "mcp-server-filesystem" || fs.Env["MCP_TOKEN"] != "secret" {
		t.Fatalf("filesystem MCP config = %#v, want stdio server", fs)
	}
	if docs := config.MCPServers["docs"]; docs.Type != "http" || docs.URL != "https://docs.example/mcp" || docs.Headers["Authorization"] != "Bearer token" {
		t.Fatalf("docs MCP config = %#v, want HTTP server", docs)
	}
}

func TestPromptCommandRequiresNativeSessionID(t *testing.T) {
	_, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  "session-1",
		CWD: "/work",
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello"}},
	})
	if err == nil || !strings.Contains(err.Error(), "session id must be a UUID") {
		t.Fatalf("PromptCommand error = %v, want UUID session id required", err)
	}
}

func TestPromptCommandRejectsUnsupportedMCPServer(t *testing.T) {
	_, err := claudecodeadapter.PromptCommand(commandbridge.Session{
		ID:  testClaudeSessionID,
		CWD: "/work",
		MCPServers: []runtimeacp.MCPServer{{
			Type: "acp",
			ID:   "hosted",
			Name: "Hosted",
		}},
	}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello claude"}},
	})
	if err == nil || !strings.Contains(err.Error(), `mcp server "Hosted": command or url is required`) {
		t.Fatalf("PromptCommand error = %v, want unsupported MCP server", err)
	}
}

func TestNewServerRunsLogoutCommand(t *testing.T) {
	installFakeCommand(t, "claude", `
if [ "$1" != "auth" ] || [ "$2" != "logout" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
printf 'logged out\n'
`)
	client := acptest.NewClient(t, newTestServer("test"))

	resp := client.Request("logout", map[string]any{})
	var result map[string]any
	resp.ResultInto(t, &result)
	if len(result) != 0 {
		t.Fatalf("logout result = %#v, want empty object", result)
	}
}

func TestNewServerRunsAuthenticateCommand(t *testing.T) {
	installFakeCommand(t, "claude", `
if [ "$1" != "/login" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
printf 'logged in\n'
`)
	client := acptest.NewClient(t, newTestServer("test"))

	resp := client.Request("authenticate", map[string]any{"methodId": "agent-login"})
	var result map[string]any
	resp.ResultInto(t, &result)
	if len(result) != 0 {
		t.Fatalf("authenticate result = %#v, want empty object", result)
	}
}

func TestNewServerWithRunnerUsesHostRunner(t *testing.T) {
	var got adapterprocess.Spec
	runner := commandbridge.RunnerFunc(func(_ context.Context, spec adapterprocess.Spec) (adapterprocess.Result, error) {
		got = spec
		return adapterprocess.Result{}, nil
	})
	client := acptest.NewClient(t, claudecodeadapter.NewServerWithRunner("test", runner))

	resp := client.Request("authenticate", map[string]any{"methodId": "agent-login"})
	var result map[string]any
	resp.ResultInto(t, &result)
	if got.Command != "claude" || len(got.Args) != 1 || got.Args[0] != "/login" {
		t.Fatalf("runner command = %q args=%#v, want claude /login", got.Command, got.Args)
	}
}

func TestNewServerMapsPromptAuthFailure(t *testing.T) {
	installFakeCommand(t, "claude", `
if [ "$1" != "--print" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
echo "Authentication required. Please run claude /login." >&2
exit 1
`)
	client := acptest.NewClient(t, newTestServer("test"))
	client.Request("initialize", map[string]any{})
	createdResponses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": t.TempDir()},
	})
	if len(createdResponses) != 1 {
		t.Fatalf("create responses = %#v, want session response", createdResponses)
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	createdResponses[0].ResultInto(t, &session)

	responses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": session.SessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "hello"}},
		},
	})
	if len(responses) != 3 {
		t.Fatalf("responses = %#v, want tool start + tool finish + auth error", responses)
	}
	if responses[2].Error == nil || responses[2].Error.Code != -32000 || responses[2].Error.Message != "Authentication required" {
		t.Fatalf("prompt error = %#v, want auth required", responses[2].Error)
	}
	raw, _ := json.Marshal(responses[2].Error.Data)
	if !strings.Contains(string(raw), "claude /login") {
		t.Fatalf("auth error data = %s, want login hint", raw)
	}
}

func TestNewServerStreamsNativeClaudeOutput(t *testing.T) {
	installFakeCommand(t, "claude", `
if [ "$1" != "--print" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"go test ./..."}}]}}\n'
sleep 0.05
printf '{"type":"assistant","message":{"content":[{"type":"thinking","id":"thought-1","thinking":"checking"},{"type":"text","text":"chunk one chunk two"}]}}\n'
printf '{"type":"result","usage":{"input_tokens":10,"output_tokens":5,"context_window":100}}\n'
printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}}\n'
`)
	client := acptest.NewClient(t, newTestServer("test"))
	client.Request("initialize", map[string]any{})
	createdResponses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": t.TempDir()},
	})
	if len(createdResponses) != 1 {
		t.Fatalf("create responses = %#v, want session response", createdResponses)
	}
	created := createdResponses[0]
	var session struct {
		SessionID string `json:"sessionId"`
	}
	created.ResultInto(t, &session)
	if session.SessionID == "" {
		t.Fatal("session id is empty")
	}

	responses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": session.SessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "hello"}},
		},
	})
	if len(responses) < 4 {
		t.Fatalf("got %d responses, want tool start + streamed update(s) + tool finish + prompt response: %#v", len(responses), responses)
	}
	start := decodeSessionUpdate(t, responses[0])
	if start.Update.SessionUpdate != "tool_call" ||
		start.Update.Status != "in_progress" ||
		start.Update.ToolCallID == "" ||
		start.Update.Title != "Run claude" ||
		start.Update.RawInput["command"] == "" {
		t.Fatalf("tool start = %#v, want native Claude command metadata", start)
	}
	innerStart := decodeSessionUpdate(t, responses[1])
	if innerStart.Update.SessionUpdate != "tool_call" ||
		innerStart.Update.ToolCallID != "tool-1" ||
		innerStart.Update.Kind != "execute" ||
		innerStart.Update.Status != "in_progress" {
		t.Fatalf("inner tool start = %#v, want parsed Claude tool start", innerStart)
	}
	thought := decodeSessionUpdate(t, responses[2])
	if thought.Update.SessionUpdate != "agent_thought_chunk" || decodeChunkText(t, thought.Update.Content) != "checking" {
		t.Fatalf("thought = %#v, want parsed thinking chunk", thought)
	}
	message := decodeSessionUpdate(t, responses[3])
	if message.Update.SessionUpdate != "agent_message_chunk" || decodeChunkText(t, message.Update.Content) != "chunk one chunk two" {
		t.Fatalf("message = %#v, want parsed Claude answer", message)
	}
	usage := decodeSessionUpdate(t, responses[4])
	if usage.Update.SessionUpdate != "usage_update" || usage.Update.Used != 15 || usage.Update.Size != 100 {
		t.Fatalf("usage = %#v, want parsed Claude usage", usage)
	}
	innerFinish := decodeSessionUpdate(t, responses[5])
	if innerFinish.Update.SessionUpdate != "tool_call_update" ||
		innerFinish.Update.ToolCallID != "tool-1" ||
		innerFinish.Update.Kind != "execute" ||
		innerFinish.Update.Status != "completed" ||
		!strings.Contains(string(innerFinish.Update.Content), "ok") {
		t.Fatalf("inner tool finish = %#v, want parsed Claude tool finish", innerFinish)
	}
	finish := decodeSessionUpdate(t, responses[len(responses)-3])
	if finish.Update.SessionUpdate != "tool_call_update" ||
		finish.Update.ToolCallID != start.Update.ToolCallID ||
		finish.Update.Status != "completed" ||
		len(finish.Update.Content) != 0 {
		t.Fatalf("tool finish = %#v, want completed native Claude command", finish)
	}
	info := decodeSessionUpdate(t, responses[len(responses)-2])
	if info.Update.SessionUpdate != "session_info_update" ||
		info.Update.Title != "hello" ||
		info.Update.UpdatedAt == "" {
		t.Fatalf("session info = %#v, want transcript metadata", info)
	}
	var promptResult struct {
		StopReason string `json:"stopReason"`
	}
	responses[len(responses)-1].ResultInto(t, &promptResult)
	if promptResult.StopReason != "end_turn" {
		t.Fatalf("stop reason = %q, want end_turn", promptResult.StopReason)
	}
}

func TestNewServerResumesClaudeSessionAfterFirstPrompt(t *testing.T) {
	argLog := filepath.Join(t.TempDir(), "claude-args.log")
	installFakeCommand(t, "claude", `
printf '%s\037' "$*" >> '`+argLog+`'
if [ "$1" != "--print" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
printf '{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}\n'
`)
	client := acptest.NewClient(t, newTestServer("test"))
	client.Request("initialize", map[string]any{})
	createdResponses := client.Send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": t.TempDir()},
	})
	var session struct {
		SessionID string `json:"sessionId"`
	}
	if len(createdResponses) != 1 {
		t.Fatalf("create responses = %#v, want session response", createdResponses)
	}
	createdResponses[0].ResultInto(t, &session)

	client.Send(promptRequest(3, session.SessionID, "first"))
	client.Send(promptRequest(4, session.SessionID, "second"))

	raw, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("read arg log: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\x1f"), "\x1f")
	if len(lines) != 2 {
		t.Fatalf("arg log = %q, want two prompt invocations", raw)
	}
	if !strings.Contains(lines[0], "--session-id "+session.SessionID) || strings.Contains(lines[0], "--resume "+session.SessionID) {
		t.Fatalf("first prompt args = %q, want --session-id only", lines[0])
	}
	if !strings.Contains(lines[1], "--resume "+session.SessionID) || strings.Contains(lines[1], "--session-id "+session.SessionID) {
		t.Fatalf("second prompt args = %q, want --resume only", lines[1])
	}
}

func TestNewServerRequestsPermissionFromClaudeStream(t *testing.T) {
	installFakeCommand(t, "claude", `
if [ "$1" != "--print" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
printf '{"type":"permission_request","toolUse":{"toolUseId":"tool-1","name":"Bash","input":{"command":"go test ./..."}},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"reject","name":"Reject","kind":"reject_once"}]}\n'
printf '{"type":"assistant","message":{"content":[{"type":"text","text":"allowed"}]}}\n'
`)
	client := acptest.NewLiveClient(t, newTestServer("test"), acptest.WithAutoAllowPermissions())
	client.Request("initialize", "initialize", map[string]any{}, time.Second)
	createdResponses := client.Request("new-session", "session/new", map[string]any{"cwd": t.TempDir()}, time.Second)
	var session struct {
		SessionID string `json:"sessionId"`
	}
	createdResponses[len(createdResponses)-1].ResultInto(t, &session)

	responses := client.PromptText("prompt", session.SessionID, "hello", time.Second)
	if len(responses) != 6 {
		t.Fatalf("responses = %#v, want tool start + permission + answer + tool finish + session info + prompt result", responses)
	}
	permission := decodePermissionRequest(t, responses[1])
	if permission.SessionID != session.SessionID ||
		permission.ToolCall.ToolCallID != "tool-1" ||
		permission.ToolCall.Title != "Bash" ||
		permission.ToolCall.Kind != "execute" ||
		permission.ToolCall.Status != "pending" ||
		permission.ToolCall.RawInput["command"] != "go test ./..." ||
		len(permission.Options) != 2 ||
		permission.Options[0].OptionID != "allow" ||
		permission.Options[1].OptionID != "reject" {
		t.Fatalf("permission = %#v, want Claude stream permission request", permission)
	}
	answer := decodeSessionUpdate(t, responses[2])
	if answer.Update.SessionUpdate != "agent_message_chunk" || decodeChunkText(t, answer.Update.Content) != "allowed" {
		t.Fatalf("answer = %#v, want stream continuation after approval", answer)
	}
	info := decodeSessionUpdate(t, responses[4])
	if info.Update.SessionUpdate != "session_info_update" ||
		info.Update.Title != "hello" ||
		info.Update.UpdatedAt == "" {
		t.Fatalf("session info = %#v, want transcript metadata", info)
	}
	var promptResult struct {
		StopReason string `json:"stopReason"`
	}
	responses[5].ResultInto(t, &promptResult)
	if promptResult.StopReason != "end_turn" {
		t.Fatalf("stop reason = %q, want end_turn", promptResult.StopReason)
	}
}

func TestNewServerStopsClaudeStreamWhenPermissionDenied(t *testing.T) {
	tests := []struct {
		name       string
		option     acptest.LiveClientOption
		wantReason string
	}{
		{
			name:       "rejected",
			option:     acptest.WithAutoRejectPermissions(),
			wantReason: "permission rejected for Bash",
		},
		{
			name:       "cancelled",
			option:     acptest.WithAutoCancelPermissions(),
			wantReason: "permission cancelled for Bash",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installFakeCommand(t, "claude", `
if [ "$1" != "--print" ]; then
  echo "unexpected command: $*" >&2
  exit 64
fi
printf '{"type":"permission_request","toolUse":{"toolUseId":"tool-1","name":"Bash","input":{"command":"go test ./..."}},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"reject","name":"Reject","kind":"reject_once"}]}\n'
printf '{"type":"assistant","message":{"content":[{"type":"text","text":"should not continue"}]}}\n'
`)
			client := acptest.NewLiveClient(t, newTestServer("test"), tt.option)
			client.Request("initialize", "initialize", map[string]any{}, time.Second)
			createdResponses := client.Request("new-session", "session/new", map[string]any{"cwd": t.TempDir()}, time.Second)
			var session struct {
				SessionID string `json:"sessionId"`
			}
			createdResponses[len(createdResponses)-1].ResultInto(t, &session)

			responses := client.PromptText("prompt", session.SessionID, "hello", time.Second)
			if len(responses) < 3 {
				t.Fatalf("responses = %#v, want tool start + permission request + prompt error", responses)
			}
			permission := decodePermissionRequest(t, responses[1])
			if permission.ToolCall.ToolCallID != "tool-1" ||
				permission.ToolCall.Title != "Bash" ||
				permission.ToolCall.Kind != "execute" {
				t.Fatalf("permission = %#v, want Claude stream permission request", permission)
			}
			for _, response := range responses {
				if response.Method != "session/update" {
					continue
				}
				update := decodeSessionUpdate(t, response)
				if update.Update.SessionUpdate == "agent_message_chunk" {
					t.Fatalf("responses = %#v, did not expect assistant continuation after denied permission", responses)
				}
			}
			final := responses[len(responses)-1]
			if final.Error == nil ||
				final.Error.Message != "prompt command failed" ||
				!strings.Contains(fmt.Sprint(final.Error.Data), tt.wantReason) {
				t.Fatalf("final response = %#v, want prompt command failed with %q", final, tt.wantReason)
			}
		})
	}
}

func TestPromptCommandRequiresWorkspace(t *testing.T) {
	_, err := claudecodeadapter.PromptCommand(commandbridge.Session{}, runtimeacp.PromptParams{
		Prompt: []runtimeacp.ContentBlock{{Type: "text", Text: "hello"}},
	})
	if err == nil || !strings.Contains(err.Error(), "session cwd is required") {
		t.Fatalf("PromptCommand error = %v, want cwd required", err)
	}
}

func TestClaudeStreamParserMapsJSONL(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})
	chunks := []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Edit","input":{"file_path":"main.go"}}]}}` + "\n",
		`{"type":"assistant","message":{"content":[{"type":"thinking","id":"think-1","thinking":"planning"},{"type":"text","text":"done"}]}}` + "\n",
		`{"type":"result","result":"done","usage":{"input_tokens":2,"cache_creation_input_tokens":3,"cache_read_input_tokens":5,"output_tokens":7,"thinking_tokens":11,"context_window":1000}}` + "\n",
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"patched","is_error":false}]}}` + "\n",
	}
	var events []commandbridge.StreamEvent
	for _, chunk := range chunks {
		parsed, err := parser.Parse([]byte(chunk))
		if err != nil {
			t.Fatalf("Parse returned error: %v", err)
		}
		events = append(events, parsed...)
	}
	flushed, err := parser.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	events = append(events, flushed...)
	if len(events) != 5 {
		t.Fatalf("events len = %d, want 5: %#v", len(events), events)
	}
	if events[0].Update["sessionUpdate"] != "tool_call" ||
		events[0].Update["toolCallId"] != "tool-1" ||
		events[0].Update["kind"] != "edit" {
		t.Fatalf("tool start = %#v, want edit tool start", events[0].Update)
	}
	if events[1].Update["sessionUpdate"] != "agent_thought_chunk" {
		t.Fatalf("thought = %#v, want thinking chunk", events[1].Update)
	}
	if events[2].Update["sessionUpdate"] != "agent_message_chunk" || parser.Transcript() != "done" {
		t.Fatalf("message = %#v transcript=%q, want answer transcript", events[2].Update, parser.Transcript())
	}
	if events[3].Update["sessionUpdate"] != "usage_update" ||
		events[3].Update["used"] != 28 ||
		events[3].Update["size"] != 1000 {
		t.Fatalf("usage = %#v, want summed usage", events[3].Update)
	}
	if events[4].Update["sessionUpdate"] != "tool_call_update" ||
		events[4].Update["toolCallId"] != "tool-1" ||
		events[4].Update["status"] != "completed" {
		t.Fatalf("tool finish = %#v, want completed tool", events[4].Update)
	}
}

func TestClaudeStreamParserMapsPermissionRequest(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})

	events, err := parser.Parse([]byte(`{"type":"permission_request","toolUse":{"toolUseId":"tool-1","name":"Bash","input":{"command":"go test ./..."}},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"reject","name":"Reject","kind":"reject_once"}]}` + "\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events len = %d, want permission request: %#v", len(events), events)
	}
	req := events[0].PermissionRequest
	if req == nil {
		t.Fatalf("event = %#v, want permission request", events[0])
	}
	rawInput, _ := req.RawInput.(map[string]any)
	if req.ToolCallID != "tool-1" ||
		req.Title != "Bash" ||
		req.Kind != "execute" ||
		rawInput["command"] != "go test ./..." {
		t.Fatalf("permission request = %#v, want Claude tool permission", req)
	}
	if len(req.Options) != 2 ||
		req.Options[0].OptionID != "allow" ||
		req.Options[0].Kind != "allow_once" ||
		req.Options[1].OptionID != "reject" ||
		req.Options[1].Kind != "reject_once" {
		t.Fatalf("permission options = %#v, want allow/reject", req.Options)
	}
}

func TestClaudeStreamParserMapsPermissionRequestAliases(t *testing.T) {
	tests := []struct {
		name       string
		line       string
		wantID     string
		wantTitle  string
		wantKind   string
		wantRawKey string
		wantRawVal string
		wantOpts   []commandbridge.PermissionOption
	}{
		{
			name:       "snake case tool call and permission options",
			line:       `{"type":"approval_requested","tool_call":{"tool_call_id":"mcp-1","tool_name":"MCP Search","arguments":{"query":"permissions"}},"permission_options":[{"option_id":"allow-session","name":"Allow for session","kind":"allow_always"},{"option_id":"deny-once","name":"Deny once","kind":"reject_once"}]}`,
			wantID:     "mcp-1",
			wantTitle:  "MCP Search",
			wantKind:   "mcp",
			wantRawKey: "query",
			wantRawVal: "permissions",
			wantOpts: []commandbridge.PermissionOption{
				{OptionID: "allow-session", Name: "Allow for session", Kind: "allow_always"},
				{OptionID: "deny-once", Name: "Deny once", Kind: "reject_once"},
			},
		},
		{
			name:       "mcp tool call fields",
			line:       `{"type":"permission_request","tool_call":{"tool_call_id":"mcp-2","type":"mcp_tool_call","server":"docs","tool":"search","arguments":{"query":"acp"}}}`,
			wantID:     "mcp-2",
			wantTitle:  "docs/search",
			wantKind:   "mcp",
			wantRawKey: "query",
			wantRawVal: "acp",
			wantOpts: []commandbridge.PermissionOption{
				{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		},
		{
			name:       "tool use shape and choices options",
			line:       `{"type":"can_use_tool","tool_use":{"id":"bash-1","name":"Bash","input":{"command":"make test"}},"choices":[{"value":"allow-once","title":"Allow once","type":"allow_once"},{"value":"reject-once","title":"Reject","type":"reject_once"}]}`,
			wantID:     "bash-1",
			wantTitle:  "Bash",
			wantKind:   "execute",
			wantRawKey: "command",
			wantRawVal: "make test",
			wantOpts: []commandbridge.PermissionOption{
				{OptionID: "allow-once", Name: "Allow once", Kind: "allow_once"},
				{OptionID: "reject-once", Name: "Reject", Kind: "reject_once"},
			},
		},
		{
			name:       "defaults permission options when missing",
			line:       `{"type":"permission_request","tool":{"id":"read-1","name":"Read","input":{"path":"README.md"}}}`,
			wantID:     "read-1",
			wantTitle:  "Read",
			wantKind:   "read",
			wantRawKey: "path",
			wantRawVal: "README.md",
			wantOpts: []commandbridge.PermissionOption{
				{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})
			events, err := parser.Parse([]byte(tt.line + "\n"))
			if err != nil {
				t.Fatalf("Parse returned error: %v", err)
			}
			if len(events) != 1 || events[0].PermissionRequest == nil {
				t.Fatalf("events = %#v, want one permission request", events)
			}
			req := events[0].PermissionRequest
			if req.ToolCallID != tt.wantID ||
				req.Title != tt.wantTitle ||
				req.Kind != tt.wantKind {
				t.Fatalf("permission request = %#v, want id/title/kind %q/%q/%q", req, tt.wantID, tt.wantTitle, tt.wantKind)
			}
			rawInput, _ := req.RawInput.(map[string]any)
			if rawInput[tt.wantRawKey] != tt.wantRawVal {
				t.Fatalf("raw input = %#v, want %s=%q", rawInput, tt.wantRawKey, tt.wantRawVal)
			}
			if len(req.Options) != len(tt.wantOpts) {
				t.Fatalf("options = %#v, want %#v", req.Options, tt.wantOpts)
			}
			for i := range tt.wantOpts {
				if req.Options[i] != tt.wantOpts[i] {
					t.Fatalf("option %d = %#v, want %#v", i, req.Options[i], tt.wantOpts[i])
				}
			}
		})
	}
}

func TestClaudeStreamParserMapsTerminalStopReason(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})

	events, err := parser.Parse([]byte(`{"type":"result","subtype":"error_max_turns","result":"partial answer","usage":{"input_tokens":4,"output_tokens":6,"context_window":128}}` + "\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events len = %d, want message + usage: %#v", len(events), events)
	}
	if events[0].Update["sessionUpdate"] != "agent_message_chunk" || parser.Transcript() != "partial answer" {
		t.Fatalf("message = %#v transcript=%q, want result text", events[0].Update, parser.Transcript())
	}
	if events[1].Update["sessionUpdate"] != "usage_update" ||
		events[1].Update["used"] != 10 ||
		events[1].Update["size"] != 128 {
		t.Fatalf("usage = %#v, want terminal usage", events[1].Update)
	}
	if got := parser.StopReason(); got != runtimeacp.StopReasonMaxTurnRequests {
		t.Fatalf("StopReason() = %q, want max_turn_requests", got)
	}
}

func TestClaudeStreamParserMapsCancelledStopReason(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})

	events, err := parser.Parse([]byte(`{"type":"result","subtype":"cancelled","usage":{"total_tokens":3,"context_window":128}}` + "\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events len = %d, want usage update: %#v", len(events), events)
	}
	if events[0].Update["sessionUpdate"] != "usage_update" ||
		events[0].Update["used"] != 3 ||
		events[0].Update["size"] != 128 {
		t.Fatalf("usage = %#v, want terminal usage", events[0].Update)
	}
	if got := parser.StopReason(); got != runtimeacp.StopReasonCancelled {
		t.Fatalf("StopReason() = %q, want cancelled", got)
	}
}

func TestClaudeStreamParserMapsSourceShapedFixtures(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})
	fixture := strings.Join([]string{
		`{"type":"permission_request","toolUse":{"toolUseId":"tool-1","name":"Bash","input":{"command":"go test ./..."}},"options":[{"optionId":"allow-session","name":"Allow for session","kind":"allow_always"},{"optionId":"deny-once","name":"Deny once","kind":"reject_once"}]}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking","id":"think-1","thinking":"checking tests"},{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"go test ./..."}},{"type":"text","text":"done"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}}`,
		`{"type":"result","subtype":"success","usage":{"input_tokens":"4","cache_read_input_tokens":2,"output_tokens":6,"context_window_tokens":128}}`,
		"",
	}, "\n")

	events, err := parser.Parse([]byte(fixture))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 6 {
		t.Fatalf("events len = %d, want 6: %#v", len(events), events)
	}
	req := events[0].PermissionRequest
	if req == nil {
		t.Fatalf("event = %#v, want permission request", events[0])
	}
	rawInput, _ := req.RawInput.(map[string]any)
	if req.ToolCallID != "tool-1" ||
		req.Title != "Bash" ||
		req.Kind != "execute" ||
		rawInput["command"] != "go test ./..." ||
		len(req.Options) != 2 ||
		req.Options[0].OptionID != "allow-session" ||
		req.Options[0].Kind != "allow_always" ||
		req.Options[1].OptionID != "deny-once" ||
		req.Options[1].Kind != "reject_once" {
		t.Fatalf("permission request = %#v, rawInput=%#v, want source-shaped Bash permission", req, rawInput)
	}
	if events[1].Update["sessionUpdate"] != "agent_thought_chunk" ||
		updateText(events[1].Update) != "checking tests" {
		t.Fatalf("thought = %#v, want thinking text", events[1].Update)
	}
	if events[2].Update["sessionUpdate"] != "tool_call" ||
		events[2].Update["toolCallId"] != "tool-1" ||
		events[2].Update["kind"] != "execute" {
		t.Fatalf("tool start = %#v, want Bash tool start", events[2].Update)
	}
	if events[3].Update["sessionUpdate"] != "agent_message_chunk" ||
		parser.Transcript() != "done" {
		t.Fatalf("message = %#v transcript=%q, want answer transcript", events[3].Update, parser.Transcript())
	}
	if events[4].Update["sessionUpdate"] != "tool_call_update" ||
		events[4].Update["status"] != "completed" ||
		events[4].Update["rawOutput"] != "ok" {
		t.Fatalf("tool finish = %#v, want completed tool output", events[4].Update)
	}
	if events[5].Update["sessionUpdate"] != "usage_update" ||
		events[5].Update["used"] != 12 ||
		events[5].Update["size"] != 128 {
		t.Fatalf("usage = %#v, want source-shaped usage", events[5].Update)
	}
	if got := parser.StopReason(); got != runtimeacp.StopReasonEndTurn {
		t.Fatalf("StopReason() = %q, want end_turn", got)
	}
}

func TestClaudeStreamParserPreservesStructuredToolOutput(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})

	events, err := parser.Parse([]byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":{"stdout":"ok\n","stderr":"warn\n","exit_code":2},"is_error":true}]}}` + "\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events len = %d, want one tool finish: %#v", len(events), events)
	}
	if events[0].Update["sessionUpdate"] != "tool_call_update" ||
		events[0].Update["toolCallId"] != "tool-1" ||
		events[0].Update["status"] != "failed" {
		t.Fatalf("tool finish = %#v, want failed tool finish", events[0].Update)
	}
	rawOutput, ok := events[0].Update["rawOutput"].(map[string]any)
	if !ok {
		t.Fatalf("rawOutput = %#v, want structured map", events[0].Update["rawOutput"])
	}
	if rawOutput["stdout"] != "ok\n" || rawOutput["stderr"] != "warn\n" || rawOutput["exit_code"] != float64(2) {
		t.Fatalf("rawOutput = %#v, want stdout/stderr/exit_code preserved", rawOutput)
	}
}

func TestClaudeStreamParserMarksProviderRejectedToolsFailed(t *testing.T) {
	tests := []struct {
		name  string
		block string
	}{
		{
			name:  "denied",
			block: `{"type":"tool_result","tool_use_id":"tool-1","content":"permission denied","status":"denied"}`,
		},
		{
			name:  "rejected",
			block: `{"type":"tool_result","tool_use_id":"tool-1","content":"operator rejected","state":"rejected"}`,
		},
		{
			name:  "blocked in nested content",
			block: `{"type":"tool_result","tool_use_id":"tool-1","content":{"status":"blocked_by_policy","stderr":"blocked"}}`,
		},
		{
			name:  "nonzero nested exit code",
			block: `{"type":"tool_result","tool_use_id":"tool-1","content":{"stdout":"ok\n","stderr":"warn\n","exit_code":2}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})

			events, err := parser.Parse([]byte(`{"type":"user","message":{"content":[` + tt.block + `]}}` + "\n"))
			if err != nil {
				t.Fatalf("Parse returned error: %v", err)
			}
			if len(events) != 1 {
				t.Fatalf("events len = %d, want one tool finish: %#v", len(events), events)
			}
			if events[0].Update["sessionUpdate"] != "tool_call_update" ||
				events[0].Update["toolCallId"] != "tool-1" ||
				events[0].Update["status"] != "failed" {
				t.Fatalf("tool finish = %#v, want failed tool finish", events[0].Update)
			}
		})
	}
}

func TestClaudeStreamParserClassifiesProviderTools(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})
	events, err := parser.Parse([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"web-1","name":"WebSearch","input":{"query":"acp"}},{"type":"tool_use","id":"task-1","name":"TaskCreate","input":{"description":"review"}},{"type":"tool_use","id":"memory-1","name":"MemoryRecall","input":{"query":"project"}},{"type":"tool_use","id":"todo-1","name":"TodoWrite","input":{"todos":[]}},{"type":"tool_use","id":"plan-1","name":"ExitPlanMode","input":{"plan":"ship"}},{"type":"tool_use","id":"mcp-1","name":"mcp__docs__search","input":{"query":"acp"}}]}}` + "\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 7 || events[4].Update["sessionUpdate"] != "plan" || !reflect.DeepEqual(events[4].Update["entries"], []any{}) {
		t.Fatalf("want six tool starts and an empty plan replacement, got %#v", events)
	}
	events = append(events[:4], events[5:]...)
	wants := map[string]string{
		"web-1":    "fetch",
		"task-1":   "task",
		"memory-1": "memory",
		"todo-1":   "todo",
		"plan-1":   "plan",
		"mcp-1":    "mcp",
	}
	for _, event := range events {
		id, _ := event.Update["toolCallId"].(string)
		if got := event.Update["kind"]; got != wants[id] {
			t.Fatalf("tool %s kind = %v, want %s", id, got, wants[id])
		}
	}
}

func TestClaudeStreamParserCarriesToolMetadataToResult(t *testing.T) {
	parser := claudecodeadapter.NewStreamParser(commandbridge.Session{}, runtimeacp.PromptParams{})
	events, err := parser.Parse([]byte(
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"mcp-1","name":"mcp__docs__search","input":{"query":"acp"}}]}}` + "\n" +
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"mcp-1","content":"ok"}]}}` + "\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events len = %d, want tool start + finish: %#v", len(events), events)
	}
	finish := events[1].Update
	if finish["sessionUpdate"] != "tool_call_update" ||
		finish["toolCallId"] != "mcp-1" ||
		finish["title"] != "mcp__docs__search" ||
		finish["kind"] != "mcp" ||
		finish["status"] != "completed" {
		t.Fatalf("tool finish = %#v, want MCP metadata carried from start", finish)
	}
}

type sessionUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate     string          `json:"sessionUpdate"`
		ToolCallID        string          `json:"toolCallId"`
		Title             string          `json:"title"`
		Kind              string          `json:"kind"`
		Status            string          `json:"status"`
		RawInput          map[string]any  `json:"rawInput"`
		Used              int             `json:"used"`
		Size              int             `json:"size"`
		Content           json.RawMessage `json:"content"`
		UpdatedAt         string          `json:"updatedAt"`
		AvailableCommands []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Input       struct {
				Hint string `json:"hint"`
			} `json:"input"`
		} `json:"availableCommands"`
	} `json:"update"`
}

type permissionRequest struct {
	SessionID string `json:"sessionId"`
	ToolCall  struct {
		ToolCallID string         `json:"toolCallId"`
		Title      string         `json:"title"`
		Kind       string         `json:"kind"`
		Status     string         `json:"status"`
		RawInput   map[string]any `json:"rawInput"`
	} `json:"toolCall"`
	Options []struct {
		OptionID string `json:"optionId"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
	} `json:"options"`
}

func decodeSessionUpdate(t testing.TB, response acptest.Response) sessionUpdate {
	t.Helper()
	if response.Method != "session/update" {
		t.Fatalf("response method = %q, want session/update", response.Method)
	}
	var update sessionUpdate
	response.ParamsInto(t, &update)
	return update
}

func decodePermissionRequest(t testing.TB, response acptest.Response) permissionRequest {
	t.Helper()
	if response.Method != "session/request_permission" {
		t.Fatalf("response method = %q, want session/request_permission", response.Method)
	}
	var req permissionRequest
	response.ParamsInto(t, &req)
	return req
}

func decodeChunkText(t testing.TB, raw json.RawMessage) string {
	t.Helper()
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		t.Fatalf("decode chunk content: %v\n%s", err, string(raw))
	}
	return content.Text
}

func updateText(update map[string]any) string {
	content, _ := update["content"].(map[string]any)
	text, _ := content["text"].(string)
	return text
}

func promptRequest(id int, sessionID, prompt string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": prompt}},
		},
	}
}

func installFakeCommand(t testing.TB, name string, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake command is Unix-only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0o755); err != nil {
		t.Fatalf("write fake %s command: %v", name, err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// newTestServer deliberately supplies a runner without CommandStarter. Most
// bridge tests verify unrelated ACP behavior against a deterministic fake
// Claude executable; command discovery itself has focused process tests.
func newTestServer(version string) *acp.Server {
	return claudecodeadapter.NewServerWithRunner(version, testProcessRunner{})
}

type testProcessRunner struct{}

func (testProcessRunner) Run(ctx context.Context, spec adapterprocess.Spec) (adapterprocess.Result, error) {
	return adapterprocess.Run(ctx, spec)
}

func (testProcessRunner) RunStream(ctx context.Context, spec adapterprocess.Spec, onStdout func([]byte) error) (adapterprocess.Result, error) {
	return adapterprocess.RunStream(ctx, spec, onStdout)
}

func assertNoPackageRunnerCommand(t testing.TB, command string) {
	t.Helper()
	switch command {
	case "npx", "npm", "node", "bun", "sh", "bash", "zsh", "cmd", "powershell", "pwsh":
		t.Fatalf("command = %q, want fixed native CLI without package runner or shell", command)
	}
}

func indexOfArg(args []string, want string) int {
	for i, arg := range args {
		if arg == want {
			return i
		}
	}
	return -1
}
