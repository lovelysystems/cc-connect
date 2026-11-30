package claudecode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestHandleResultParsesUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)

	raw := map[string]any{
		"type":       "result",
		"result":     "done",
		"session_id": "test-session",
		"usage": map[string]any{
			"input_tokens":  float64(150000),
			"output_tokens": float64(2000),
		},
	}

	cs.handleResult(raw)

	evt := <-cs.events
	if evt.InputTokens != 150000 {
		t.Errorf("InputTokens = %d, want 150000", evt.InputTokens)
	}
	if evt.OutputTokens != 2000 {
		t.Errorf("OutputTokens = %d, want 2000", evt.OutputTokens)
	}
	if !evt.Done {
		t.Errorf("regular result event Done = false, want true")
	}
}

// TestHandleResultCompactionSubtypeIsNotTerminal is a regression test for
// issue #481: Claude Code's mid-turn context compaction emits a
// `type:"result"` event with `subtype:"compact"` (newer CLI) or
// `subtype:"compaction"` (older CLI). The engine must keep the turn
// running, so the emitted EventResult must have Done=false.
func TestHandleResultCompactionSubtypeIsNotTerminal(t *testing.T) {
	cases := []string{"compact", "compaction"}
	for _, subtype := range cases {
		t.Run(subtype, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cs := &claudeSession{
				events: make(chan core.Event, 4),
				ctx:    ctx,
			}
			cs.sessionID.Store("test-session")
			cs.alive.Store(true)

			cs.handleResult(map[string]any{
				"type":       "result",
				"subtype":    subtype,
				"isCompact":  true,
				"session_id": "test-session",
			})

			select {
			case evt := <-cs.events:
				if evt.Type != core.EventResult {
					t.Fatalf("event type = %q, want %q", evt.Type, core.EventResult)
				}
				if evt.Done {
					t.Errorf("compaction result Done = true, want false (turn must continue)")
				}
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for EventResult")
			}
		})
	}
}

// TestIsCompactionResult covers both accepted subtype spellings and the
// negative case (regular result with no subtype).
func TestIsCompactionResult(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
		want bool
	}{
		{"nil_subtype", map[string]any{"type": "result"}, false},
		{"empty_subtype", map[string]any{"type": "result", "subtype": ""}, false},
		{"success_subtype", map[string]any{"type": "result", "subtype": "success"}, false},
		{"compact_subtype", map[string]any{"type": "result", "subtype": "compact"}, true},
		{"compaction_subtype", map[string]any{"type": "result", "subtype": "compaction"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCompactionResult(tc.raw); got != tc.want {
				t.Errorf("isCompactionResult(%v) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestHandleAssistantCapturesPerSubCallUsage verifies the split-source policy
// for the runtime ContextUsage snapshot used by the reply footer:
//
//   - input/cache values come from the LAST assistant event (per-sub-call),
//     so ctx % reflects the prompt size of the final inference call rather
//     than a sum that exceeds the context window.
//   - output_tokens comes from the result event (turn aggregate), since
//     stream-json assistant events carry a placeholder output_tokens=1
//     (the real per-call output count never appears in the live stream).
func TestHandleAssistantCapturesPerSubCallUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)
	cs.activeModel.Store("claude-opus-4-7[1m]") // 1M context window

	// Sub-call #1: small prompt, ~100k tokens of cached prefix.
	// Stream-json carries placeholder output_tokens=1 on assistant events.
	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{},
			"usage": map[string]any{
				"input_tokens":                float64(50),
				"output_tokens":               float64(1), // placeholder, ignored
				"cache_creation_input_tokens": float64(0),
				"cache_read_input_tokens":     float64(100_000),
			},
		},
	})
	// Drain any events emitted (none here since content is empty).
	for len(cs.events) > 0 {
		<-cs.events
	}

	// Sub-call #2 (final): same cached prefix grown to ~500k.
	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{},
			"usage": map[string]any{
				"input_tokens":                float64(80),
				"output_tokens":               float64(1), // placeholder, ignored
				"cache_creation_input_tokens": float64(2_000),
				"cache_read_input_tokens":     float64(500_000),
			},
		},
	})

	// Result event: input/cache fields are aggregated (cache_read summed
	// across many sub-calls — would clamp ctx % to 100% if used). The
	// output_tokens here IS authoritative — the real total tokens
	// generated by the model this turn.
	cs.handleResult(map[string]any{
		"type":       "result",
		"result":     "done",
		"session_id": "test-session",
		"usage": map[string]any{
			"input_tokens":                float64(130),
			"output_tokens":               float64(648), // real turn total
			"cache_creation_input_tokens": float64(2_000),
			"cache_read_input_tokens":     float64(8_000_000), // summed, would inflate ctx
		},
	})

	usage := cs.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil; expected per-sub-call snapshot")
	}
	// Input/cache: must match LAST assistant event (sub-call #2), not the
	// aggregated result.
	if usage.InputTokens != 80 {
		t.Errorf("InputTokens = %d, want 80 (last assistant)", usage.InputTokens)
	}
	if usage.CachedInputTokens != 500_000 {
		t.Errorf("CachedInputTokens = %d, want 500_000 (last assistant); 8M would indicate aggregated leak",
			usage.CachedInputTokens)
	}
	if usage.CacheCreationInputTokens != 2_000 {
		t.Errorf("CacheCreationInputTokens = %d, want 2_000", usage.CacheCreationInputTokens)
	}
	if usage.UsedTokens != 80+2_000+500_000 {
		t.Errorf("UsedTokens = %d, want %d", usage.UsedTokens, 80+2_000+500_000)
	}
	if usage.ContextWindow != 1_000_000 {
		t.Errorf("ContextWindow = %d, want 1_000_000 (opus-4-7[1m])", usage.ContextWindow)
	}
	// Output: must come from the result event, not from an assistant
	// placeholder. 648 is the real turn-total; 1 would indicate the
	// placeholder leaked through.
	if usage.OutputTokens != 648 {
		t.Errorf("OutputTokens = %d, want 648 (result aggregate)", usage.OutputTokens)
	}
	if usage.TotalTokens != usage.UsedTokens+648 {
		t.Errorf("TotalTokens = %d, want UsedTokens+648 = %d", usage.TotalTokens, usage.UsedTokens+648)
	}
	// Sanity: ctx % should be reasonable (~50%), NOT clamped at 100%.
	pct := float64(usage.UsedTokens) * 100 / float64(usage.ContextWindow)
	if pct > 90 {
		t.Errorf("ctx %% = %.1f, expected ~50%% — aggregated cache_read leaked through", pct)
	}
}

func TestHandleResultNoUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)

	raw := map[string]any{
		"type":   "result",
		"result": "done",
	}

	cs.handleResult(raw)

	evt := <-cs.events
	if evt.InputTokens != 0 {
		t.Errorf("InputTokens = %d, want 0", evt.InputTokens)
	}
	if evt.OutputTokens != 0 {
		t.Errorf("OutputTokens = %d, want 0", evt.OutputTokens)
	}
}

func TestReadLoop_ChildHoldsStdoutPipe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
	})

	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, `{"type":"system","session_id":"test-pipe"}`+"\n")
		writeDone <- err
	}()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cs := &claudeSession{
		cmd:    cmd,
		events: make(chan core.Event, 64),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	cs.alive.Store(true)
	go cs.readLoop(pr, &stderrBuf)

	timeout := time.After(5 * time.Second)
	gotEvent := false
	for {
		select {
		case err := <-writeDone:
			if err != nil {
				t.Fatal(err)
			}
			writeDone = nil
		case evt, ok := <-cs.events:
			if !ok {
				if !gotEvent {
					t.Fatal("events closed but system event lost")
				}
				return
			}
			if evt.SessionID == "test-pipe" {
				gotEvent = true
			}
		case <-timeout:
			t.Fatal("HANG: events not closed within 5s - readLoop stuck in scanner.Scan()")
		}
	}
}

func TestReadLoop_CtxCancelClosesChannels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
	})

	// "err-then-sleep" emits stderr before sleeping so that ctx cancel
	// produces a non-empty stderrBuf in readLoop's defer — exercising the
	// `case <-cs.ctx.Done()` select branch in finishReadLoop.
	cmd := helperCommand(ctx, "err-then-sleep")
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cs := &claudeSession{
		cmd:    cmd,
		events: make(chan core.Event, 64),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	cs.alive.Store(true)
	go cs.readLoop(pr, &stderrBuf)

	time.Sleep(200 * time.Millisecond)
	cancel()

	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-cs.events:
			if !ok {
				goto closed
			}
		case <-timeout:
			t.Fatal("HANG: events not closed within 5s after ctx cancel")
		}
	}
closed:
	select {
	case <-cs.done:
	case <-timeout:
		t.Fatal("HANG: done not closed within 5s after ctx cancel")
	}
}

func TestClaudeSessionClose_IdempotentNoPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := helperCommand(ctx, "stdin-eof-exit")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	cs := &claudeSession{
		cmd:                 cmd,
		stdin:               stdin,
		ctx:                 ctx,
		cancel:              cancel,
		done:                done,
		gracefulStopTimeout: 200 * time.Millisecond,
	}
	cs.alive.Store(true)

	defer func() {
		if r := recover(); r != nil {
			t.Errorf("Close panicked: %v", r)
		}
	}()

	if err := cs.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestShellJoinArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"empty", nil, ""},
		{"single_plain", []string{"--verbose"}, "--verbose"},
		{"multiple_plain", []string{"--verbose", "--model", "opus"}, "--verbose --model opus"},
		{"arg_with_space", []string{"--prompt", "hello world"}, "--prompt 'hello world'"},
		{"arg_with_tab", []string{"a\tb"}, "'a\tb'"},
		{"arg_with_newline", []string{"line1\nline2"}, "'line1\nline2'"},
		{"arg_with_single_quote", []string{"it's"}, "'it'\\''s'"},
		{"arg_with_double_quote", []string{`say "hi"`}, `'say "hi"'`},
		{"arg_with_backslash", []string{`path\to`}, `'path\to'`},
		{"mixed", []string{"--flag", "has space", "plain", "it's here"}, "--flag 'has space' plain 'it'\\''s here'"},
		{"empty_string_arg", []string{""}, ""},
		{"long_prompt", []string{"--append-system-prompt", "You are a helpful assistant.\nBe concise."}, "--append-system-prompt 'You are a helpful assistant.\nBe concise.'"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shellJoinArgs(tt.args)
			if got != tt.want {
				t.Errorf("shellJoinArgs(%v)\n  got  = %q\n  want = %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestBuildAppendSystemPrompt(t *testing.T) {
	tests := []struct {
		name           string
		agentPrompt    string
		platformPrompt string
		userAppend     string
		want           string
	}{
		{"all_empty", "", "", "", ""},
		{"agent_only", "AGENT", "", "", "AGENT"},
		{"agent_and_platform", "AGENT", "PLAT", "", "AGENT\n## Formatting\nPLAT\n"},
		{"user_only", "", "", "USER", "USER"},
		{"user_only_platform_ignored", "", "PLAT", "USER", "USER"},
		{"agent_and_user", "AGENT", "", "USER", "AGENT\nUSER"},
		{"all_three", "AGENT", "PLAT", "USER", "AGENT\n## Formatting\nPLAT\n\nUSER"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildAppendSystemPrompt(tt.agentPrompt, tt.platformPrompt, tt.userAppend)
			if got != tt.want {
				t.Errorf("buildAppendSystemPrompt(%q, %q, %q)\n  got  = %q\n  want = %q",
					tt.agentPrompt, tt.platformPrompt, tt.userAppend, got, tt.want)
			}
		})
	}
}

// TestEnsureSharedSystemPromptFile_WritesOnceAndReuses covers the 99%
// case for the #1376 workaround. The cc-connect default
// AgentSystemPrompt is written once to <ccDataDir>/agent-prompts/
// cc-connect-system.md and reused across spawns — no per-spawn write,
// no cleanup. claude only reads the file, so reuse is safe under
// concurrent spawns.
func TestEnsureSharedSystemPromptFile_WritesOnceAndReuses(t *testing.T) {
	dir := t.TempDir()
	content := "## cc-connect prompt\n" + makeFiller(10*1024)

	// First call must create the file.
	path1, err := ensureSharedSystemPromptFile(dir, content)
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(path1), "agent-prompts/cc-connect-system.md") {
		t.Errorf("path %q does not end in agent-prompts/cc-connect-system.md", path1)
	}
	got, err := os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != content {
		t.Fatalf("content mismatch after first write")
	}
	stat1, err := os.Stat(path1)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	// Second call with identical content must NOT rewrite the file
	// (mtime stays the same). This is what gives the common case
	// zero per-spawn overhead.
	time.Sleep(20 * time.Millisecond)
	path2, err := ensureSharedSystemPromptFile(dir, content)
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if path2 != path1 {
		t.Errorf("path drifted between calls: %q vs %q", path1, path2)
	}
	stat2, err := os.Stat(path2)
	if err != nil {
		t.Fatalf("stat 2: %v", err)
	}
	if !stat1.ModTime().Equal(stat2.ModTime()) {
		t.Errorf("file was rewritten despite identical content: mtime %v -> %v",
			stat1.ModTime(), stat2.ModTime())
	}
}

// TestEnsureSharedSystemPromptFile_RewritesOnContentChange covers
// cc-connect upgrades: when AgentSystemPrompt content changes between
// releases, the shared file must be refreshed automatically.
func TestEnsureSharedSystemPromptFile_RewritesOnContentChange(t *testing.T) {
	dir := t.TempDir()
	if _, err := ensureSharedSystemPromptFile(dir, "v1"); err != nil {
		t.Fatalf("ensure v1: %v", err)
	}
	path, err := ensureSharedSystemPromptFile(dir, "v2 — upgraded prompt")
	if err != nil {
		t.Fatalf("ensure v2: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "v2 — upgraded prompt" {
		t.Fatalf("file did not refresh after content change: got %q", string(got))
	}
}

// TestEnsureSharedSystemPromptFile_EmptyDirUsesTempDir guards the
// degraded path where ccDataDir was not injected (e.g. older host
// code or test harnesses) — the shared file still lands somewhere
// writable instead of failing the spawn.
func TestEnsureSharedSystemPromptFile_EmptyDirUsesTempDir(t *testing.T) {
	path, err := ensureSharedSystemPromptFile("", "hello")
	if err != nil {
		t.Fatalf("ensure with empty dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if !strings.Contains(filepath.ToSlash(path), "/agent-prompts/cc-connect-system.md") {
		t.Errorf("unexpected fallback path: %q", path)
	}
}

// TestWriteTempAppendPromptFile_UniquePerCall covers the 1% edge case:
// when the prompt includes per-session pieces (platform formatting or
// user append) two concurrent spawns must each get their own file so
// they cannot overwrite each other's content before claude reads it.
func TestWriteTempAppendPromptFile_UniquePerCall(t *testing.T) {
	// dir is auto-cleaned by t.TempDir(), so per-file Remove is unnecessary.
	dir := t.TempDir()
	a, err := writeTempAppendPromptFile(dir, "session A")
	if err != nil {
		t.Fatalf("write A: %v", err)
	}
	b, err := writeTempAppendPromptFile(dir, "session B")
	if err != nil {
		t.Fatalf("write B: %v", err)
	}
	if a == b {
		t.Fatalf("two writeTempAppendPromptFile calls returned the same path %q "+
			"— concurrent customised sessions would overwrite each other", a)
	}

	// Files must contain their own content (no cross-talk).
	gotA, _ := os.ReadFile(a)
	gotB, _ := os.ReadFile(b)
	if string(gotA) != "session A" || string(gotB) != "session B" {
		t.Errorf("cross-talk: A=%q B=%q", string(gotA), string(gotB))
	}
}

// TestWriteTempAppendPromptFile_ReadableByOtherUser guards the
// run_as_user regression from issue #1429. os.CreateTemp defaults to
// 0600 owned by the cc-connect process user; when the agent is
// spawned as a different OS user (via run_as_user), a 0600 root-owned
// file is unreadable and the agent exits with EACCES before reading
// any prompt at all. The fix is to chmod 0o644 immediately after
// write, matching ensureSharedSystemPromptFile (which writes 0o644
// via writeFileAtomic).
//
// We assert the contract two ways: (1) the on-disk mode is 0o644 —
// any reader path bit is set, no execute bits, no setuid/sticky; and
// (2) a non-owner stat-open succeeds in O_RDONLY, which is the same
// access path the spawned agent uses when it calls os.Open on the
// file path passed via --append-system-prompt-file.
func TestWriteTempAppendPromptFile_ReadableByOtherUser(t *testing.T) {
	dir := t.TempDir()
	path, err := writeTempAppendPromptFile(dir, "session X")
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	want := os.FileMode(0o644)
	if info.Mode().Perm() != want {
		t.Fatalf("per-spawn prompt file mode = %o, want %o — run_as_user target user would get EACCES (#1429)",
			info.Mode().Perm(), want)
	}

	// Non-owner open simulates the spawned agent's read path. On root
	// the kernel bypasses the mode bits, so this only fails for a
	// truly 0o000 file. We still assert it to make the regression
	// observable on systems where the test runs as a non-root user
	// (CI matrix, dev laptops).
	if _, err := os.OpenFile(path, os.O_RDONLY, 0); err != nil {
		t.Fatalf("open O_RDONLY as a non-owner: %v — file is unreadable even for an unprivileged reader", err)
	}
}

func makeFiller(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a' + byte(i%26)
	}
	return string(b)
}

// TestHandleUserEmitsToolResult is a regression test for the bug where
// claudeSession.handleUser silently dropped tool_result content blocks
// (only logging when is_error=true) instead of emitting EventToolResult.
// Without this event, engine never sees tool output and the Feishu/Slack/
// Discord progress card never renders tool results — only the final
// assistant text reaches the user.
//
// Cases covered:
//  - string content (plain text result)
//  - array content (Anthropic SDK multi-block: [{type:"text", text:"..."}])
//  - is_error=true (success=false, no exit code)
//  - is_error=true with an "Exit code N" line (exit code N)
func TestHandleUserEmitsToolResult(t *testing.T) {
	cases := []struct {
		name        string
		raw         map[string]any
		wantResult  string
		wantID      string
		wantCode    *int
		wantSuccess bool
	}{
		{
			name: "string content",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":          "tool_result",
							"tool_use_id":   "toolu_abc",
							"is_error":      false,
							"content":       "command output here",
						},
					},
				},
			},
			wantResult:  "command output here",
			wantID:      "toolu_abc",
			wantSuccess: true,
		},
		{
			name: "array content",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_def",
							"is_error":    false,
							"content": []any{
								map[string]any{"type": "text", "text": "line one"},
								map[string]any{"type": "text", "text": "line two"},
							},
						},
					},
				},
			},
			wantResult:  "line one\nline two",
			wantID:      "toolu_def",
			wantSuccess: true,
		},
		{
			name: "error result",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_err",
							"is_error":    true,
							"content":     "boom",
						},
					},
				},
			},
			wantResult:  "boom",
			wantID:      "toolu_err",
			wantSuccess: false,
		},
		{
			name: "bash error with exit code",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_git",
							"is_error":    true,
							"content":     "Exit code 128\nfatal: not a git repository",
						},
					},
				},
			},
			wantResult:  "Exit code 128\nfatal: not a git repository",
			wantID:      "toolu_git",
			wantCode:    intPtr(128),
			wantSuccess: false,
		},
		{
			name: "bash error with non-numeric exit code",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_abc_code",
							"is_error":    true,
							"content":     "Exit code abc\nsomething failed",
						},
					},
				},
			},
			wantResult:  "Exit code abc\nsomething failed",
			wantID:      "toolu_abc_code",
			wantSuccess: false,
		},
		{
			name: "bash error with exit code and no output",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_bare",
							"is_error":    true,
							"content":     "Exit code 2",
						},
					},
				},
			},
			wantResult:  "Exit code 2",
			wantID:      "toolu_bare",
			wantCode:    intPtr(2),
			wantSuccess: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cs := &claudeSession{
				events: make(chan core.Event, 4),
				ctx:    ctx,
			}
			cs.alive.Store(true)

			cs.handleUser(tc.raw)

			select {
			case evt := <-cs.events:
				if evt.Type != core.EventToolResult {
					t.Fatalf("event type = %q, want %q", evt.Type, core.EventToolResult)
				}
				if evt.ToolResult != tc.wantResult {
					t.Errorf("ToolResult = %q, want %q", evt.ToolResult, tc.wantResult)
				}
				if evt.ToolCallID != tc.wantID {
					t.Errorf("ToolCallID = %q, want %q", evt.ToolCallID, tc.wantID)
				}
				switch {
				case tc.wantCode == nil && evt.ToolExitCode != nil:
					t.Errorf("ToolExitCode = %d, want none", *evt.ToolExitCode)
				case tc.wantCode != nil && (evt.ToolExitCode == nil || *evt.ToolExitCode != *tc.wantCode):
					t.Errorf("ToolExitCode = %v, want %d", evt.ToolExitCode, *tc.wantCode)
				}
				if evt.ToolSuccess == nil || *evt.ToolSuccess != tc.wantSuccess {
					got := false
					if evt.ToolSuccess != nil {
						got = *evt.ToolSuccess
					}
					t.Errorf("ToolSuccess = %v, want %v", got, tc.wantSuccess)
				}
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for EventToolResult — handleUser dropped the tool_result")
			}
		})
	}
}

func intPtr(v int) *int { return &v }

func TestHandleAssistantEmitsToolCallID(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 4), ctx: ctx}
	cs.alive.Store(true)

	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_abc", "name": "Bash", "input": map[string]any{"command": "pwd"}},
			},
		},
	})

	select {
	case evt := <-cs.events:
		if evt.Type != core.EventToolUse || evt.ToolCallID != "toolu_abc" || evt.ToolInput != "pwd" {
			t.Fatalf("event = %+v, want tool use toolu_abc running pwd", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for EventToolUse")
	}
}

func helperCommand(ctx context.Context, mode string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess", "--", mode)
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
	return cmd
}

// TestHelperProcess lets this test binary act as a tiny external command for
// cases that need a process with controlled lifetime semantics.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	mode := os.Args[len(os.Args)-1]
	switch mode {
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "err-then-sleep":
		_, _ = os.Stderr.WriteString("helper: starting up\n")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "stdin-eof-exit":
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

// bufWriteCloser adapts a bytes.Buffer to io.WriteCloser so tests can capture
// the control_response JSON that RespondPermission writes to stdin.
type bufWriteCloser struct{ bytes.Buffer }

func (*bufWriteCloser) Close() error { return nil }

// TestHandleControlRequest_PermissionModes verifies that AskUserQuestion always
// reaches the EventPermissionRequest emit (rendering as an interactive prompt)
// regardless of permission mode, while non-question tools keep their
// auto-decision. Regression guard for the dontAsk/bypassPermissions carve-out.
func TestHandleControlRequest_PermissionModes(t *testing.T) {
	askInput := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Pick one",
				"header":   "Choice",
				"options": []any{
					map[string]any{"label": "A", "description": "first"},
					map[string]any{"label": "B", "description": "second"},
				},
			},
		},
	}
	bashInput := map[string]any{"command": "ls"}

	newRaw := func(tool string, input map[string]any) map[string]any {
		return map[string]any{
			"request_id": "req-1",
			"request": map[string]any{
				"subtype":   "can_use_tool",
				"tool_name": tool,
				"input":     input,
			},
		}
	}

	cases := []struct {
		name          string
		auto          bool
		dont          bool
		accept        bool
		tool          string
		input         map[string]any
		wantEvent     bool
		wantQuestions bool
		wantStdin     string // substring expected in stdin JSON; "" means expect no write
	}{
		{
			name:          "dontAsk lets AskUserQuestion prompt",
			dont:          true,
			tool:          "AskUserQuestion",
			input:         askInput,
			wantEvent:     true,
			wantQuestions: true,
		},
		{
			name:          "bypassPermissions lets AskUserQuestion prompt",
			auto:          true,
			tool:          "AskUserQuestion",
			input:         askInput,
			wantEvent:     true,
			wantQuestions: true,
		},
		{
			name:      "dontAsk still auto-denies Bash",
			dont:      true,
			tool:      "Bash",
			input:     bashInput,
			wantStdin: `"deny"`,
		},
		{
			name:      "bypassPermissions still auto-allows Bash",
			auto:      true,
			tool:      "Bash",
			input:     bashInput,
			wantStdin: `"allow"`,
		},
		{
			name:          "acceptEdits lets AskUserQuestion prompt",
			accept:        true,
			tool:          "AskUserQuestion",
			input:         askInput,
			wantEvent:     true,
			wantQuestions: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Isolate hook discovery from the host's real ~/.claude/settings.json:
			// settingsPaths reads claudeConfigHomeDir() first, so without this the
			// AskUserQuestion fall-through would only be green because this machine
			// happens to have no matching PermissionRequest hook. An empty config
			// dir makes tryHook find no hooks regardless of host.
			cfgDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)

			stdin := &bufWriteCloser{}
			cs := &claudeSession{
				events:  make(chan core.Event, 4),
				ctx:     ctx,
				stdin:   stdin,
				ccHooks: newCCPermissionHookRunner(cfgDir, core.SpawnOptions{}),
			}
			cs.alive.Store(true)
			cs.autoApprove.Store(tc.auto)
			cs.dontAsk.Store(tc.dont)
			cs.acceptEditsOnly.Store(tc.accept)

			cs.handleControlRequest(newRaw(tc.tool, tc.input))

			got := stdin.String()
			if tc.wantStdin == "" {
				if got != "" {
					t.Errorf("expected no control_response written to stdin, got %q", got)
				}
			} else if !strings.Contains(got, tc.wantStdin) {
				t.Errorf("stdin = %q, want substring %q", got, tc.wantStdin)
			}

			select {
			case evt := <-cs.events:
				if !tc.wantEvent {
					t.Fatalf("unexpected event emitted: %+v", evt)
				}
				if evt.Type != core.EventPermissionRequest {
					t.Errorf("event type = %q, want %q", evt.Type, core.EventPermissionRequest)
				}
				if tc.wantQuestions && len(evt.Questions) == 0 {
					t.Error("expected non-empty Questions on AskUserQuestion event")
				}
			default:
				if tc.wantEvent {
					t.Fatal("expected EventPermissionRequest, got none")
				}
			}
		})
	}
}

func newSendTestSession(t *testing.T, workDir string, opts core.SpawnOptions) (*claudeSession, *bufWriteCloser) {
	t.Helper()
	stdin := &bufWriteCloser{}
	cs := &claudeSession{
		ctx:       context.Background(),
		stdin:     stdin,
		workDir:   workDir,
		spawnOpts: opts,
	}
	cs.alive.Store(true)
	return cs, stdin
}

func TestSend_RunAsUserWritesImageAsTarget(t *testing.T) {
	sudo := installFakeSudo(t, "exec", "")
	workDir := t.TempDir()
	cs, stdin := newSendTestSession(t, workDir, core.SpawnOptions{RunAsUser: "target"})

	if err := cs.Send("look", "msg-1", []core.ImageAttachment{{MimeType: "image/png", Data: []byte("png-bytes")}}, nil); err != nil {
		t.Fatal(err)
	}

	matches, err := filepath.Glob(filepath.Join(workDir, ".cc-connect", "attachments", "img_*.png"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("saved images = %v (err %v), want one", matches, err)
	}
	if got, _ := os.ReadFile(matches[0]); string(got) != "png-bytes" {
		t.Fatalf("image content = %q", got)
	}
	if !strings.Contains(stdin.String(), matches[0]) {
		t.Fatalf("prompt does not reference %s:\n%s", matches[0], stdin.String())
	}
	if !strings.Contains(sudo.calls(t), "CC_RUNAS_WRITE_PATH") {
		t.Fatalf("image was not written through sudo; sudo log:\n%s", sudo.calls(t))
	}
}

func TestSend_RunAsUserImageSaveFailureStillSendsImage(t *testing.T) {
	installFakeSudo(t, "fail", "")
	cs, stdin := newSendTestSession(t, t.TempDir(), core.SpawnOptions{RunAsUser: "target"})

	if err := cs.Send("look", "msg-1", []core.ImageAttachment{{MimeType: "image/png", Data: []byte("png-bytes")}}, nil); err != nil {
		t.Fatal(err)
	}

	var msg struct {
		Message struct {
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Data string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdin.Bytes()), &msg); err != nil {
		t.Fatalf("decode sent message: %v\n%s", err, stdin.String())
	}
	var sawImage bool
	for _, part := range msg.Message.Content {
		switch part.Type {
		case "image":
			sawImage = part.Source.Data == base64.StdEncoding.EncodeToString([]byte("png-bytes"))
		case "text":
			if strings.Contains(part.Text, "Images also saved locally") {
				t.Fatalf("text part names a saved path although the save failed:\n%s", part.Text)
			}
		}
	}
	if !sawImage {
		t.Fatalf("image part missing after a failed save:\n%s", stdin.String())
	}
}

func TestSend_RunAsUserWritesFileAsTarget(t *testing.T) {
	sudo := installFakeSudo(t, "exec", "")
	workDir := t.TempDir()
	cs, stdin := newSendTestSession(t, workDir, core.SpawnOptions{RunAsUser: "target"})

	if err := cs.Send("read", "msg-1", nil, []core.FileAttachment{{FileName: "notes.txt", Data: []byte("hello")}}); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(workDir, ".cc-connect", "attachments", "msg-1", "notes.txt")
	if got, err := os.ReadFile(want); err != nil || string(got) != "hello" {
		t.Fatalf("file content = %q (err %v), want hello", got, err)
	}
	if !strings.Contains(stdin.String(), want) {
		t.Fatalf("prompt does not reference %s:\n%s", want, stdin.String())
	}
	if !strings.Contains(sudo.calls(t), "CC_RUNAS_WRITE_PATH") {
		t.Fatalf("file was not written through sudo; sudo log:\n%s", sudo.calls(t))
	}
}

func TestSend_RunAsUserNeverFollowsPlantedAttachmentsLink(t *testing.T) {
	installFakeSudo(t, "record", "")
	workDir := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, ".cc-connect"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workDir, ".cc-connect", "attachments")); err != nil {
		t.Fatal(err)
	}
	cs, _ := newSendTestSession(t, workDir, core.SpawnOptions{RunAsUser: "target"})

	if err := cs.Send("x", "msg-1",
		[]core.ImageAttachment{{MimeType: "image/png", Data: []byte("png")}},
		[]core.FileAttachment{{FileName: "notes.txt", Data: []byte("hello")}}); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("supervisor wrote through the planted link: %v", entries)
	}
}

func TestSend_WithoutRunAsUserWritesDirectly(t *testing.T) {
	sudo := installFakeSudo(t, "record", "")
	workDir := t.TempDir()
	cs, _ := newSendTestSession(t, workDir, core.SpawnOptions{})

	if err := cs.Send("x", "msg-1",
		[]core.ImageAttachment{{MimeType: "image/png", Data: []byte("png")}},
		[]core.FileAttachment{{FileName: "notes.txt", Data: []byte("hello")}}); err != nil {
		t.Fatal(err)
	}

	images, _ := filepath.Glob(filepath.Join(workDir, ".cc-connect", "attachments", "img_*.png"))
	if len(images) != 1 {
		t.Fatalf("saved images = %v, want one", images)
	}
	if got, err := os.ReadFile(filepath.Join(workDir, ".cc-connect", "attachments", "msg-1", "notes.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("file content = %q (err %v), want hello", got, err)
	}
	if calls := sudo.calls(t); calls != "" {
		t.Fatalf("sudo ran without run_as_user:\n%s", calls)
	}
}

func TestAskUserQuestionResultCarriesToolName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 4), ctx: ctx}
	cs.alive.Store(true)

	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_q", "name": "AskUserQuestion", "input": map[string]any{}},
			},
		},
	})
	cs.handleUser(map[string]any{
		"type": "user",
		"message": map[string]any{
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_q", "content": "answered"},
			},
		},
	})

	select {
	case evt := <-cs.events:
		if evt.Type != core.EventToolResult || evt.ToolName != "AskUserQuestion" || evt.ToolCallID != "toolu_q" {
			t.Fatalf("event = %+v, want AskUserQuestion result for toolu_q", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for EventToolResult")
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func logRecords(t *testing.T, buf *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

func newLogTestSession(t *testing.T) *claudeSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.sessionID.Store("s1")
	cs.alive.Store(true)
	return cs
}

func TestRateLimitEventLogsUsageLimit(t *testing.T) {
	allowedNested := `{"type":"rate_limit_event","session_id":"s1","rate_limit_info":{"status":"allowed","rateLimitType":"seven_day","resetsAt":1796040000,"overageStatus":"rejected","overageDisabledReason":"org_level_disabled","isUsingOverage":false,"unifiedWindows":{"seven_day":{"resetsAt":1796040000,"utilization":0.33}}}}`
	warning := `{"type":"rate_limit_event","session_id":"s1","rate_limit_info":{"status":"allowed_warning","rateLimitType":"seven_day","resetsAt":1796040000,"utilization":0.9,"surpassedThreshold":0.75,"overageStatus":"rejected","unifiedWindows":{"seven_day":{"resetsAt":1796040000,"utilization":0.9}}}}`
	topWins := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","rateLimitType":"seven_day","utilization":0.91,"unifiedWindows":{"seven_day":{"utilization":0.9}}}}`
	rejected := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"seven_day","utilization":1,"overageStatus":"rejected"}}`
	unknown := `{"type":"rate_limit_event","rate_limit_info":{"status":"paused","rateLimitType":"seven_day","utilization":0.5}}`
	noUtilization := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"five_hour"}}`
	noInfo := `{"type":"rate_limit_event","session_id":"s1"}`

	cases := []struct {
		name        string
		line        string
		level       string
		status      any
		utilization any
	}{
		{"allowed uses nested utilization", allowedNested, "INFO", "allowed", 0.33},
		{"warning uses top-level utilization", warning, "WARN", "allowed_warning", 0.9},
		{"top-level wins over nested", topWins, "WARN", "allowed_warning", 0.91},
		{"rejected", rejected, "ERROR", "rejected", float64(1)},
		{"unknown status", unknown, "WARN", "paused", 0.5},
		{"no utilization anywhere", noUtilization, "INFO", "allowed", nil},
		{"no rate_limit_info", noInfo, "WARN", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			newLogTestSession(t).handleReadLoopLine(tc.line)

			recs := logRecords(t, buf, "claude usage limit")
			if len(recs) != 1 {
				t.Fatalf("got %d usage limit lines, want 1; logs:\n%s", len(recs), buf)
			}
			rec := recs[0]
			if rec["level"] != tc.level {
				t.Errorf("level = %v, want %s", rec["level"], tc.level)
			}
			if rec["status"] != tc.status {
				t.Errorf("status = %v, want %v", rec["status"], tc.status)
			}
			if rec["utilization"] != tc.utilization {
				t.Errorf("utilization = %v, want %v", rec["utilization"], tc.utilization)
			}
			if got := logRecords(t, buf, "claudeSession: unrecognized event type"); len(got) != 0 {
				t.Errorf("rate limit event also logged as unrecognized: %v", got)
			}
		})
	}
}

func TestRateLimitEventAttributes(t *testing.T) {
	buf := captureLogs(t)
	newLogTestSession(t).handleReadLoopLine(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"seven_day","resetsAt":1796040000,"utilization":1,"overageStatus":"rejected"}}`)

	recs := logRecords(t, buf, "claude usage limit")
	if len(recs) != 1 {
		t.Fatalf("got %d usage limit lines, want 1", len(recs))
	}
	rec := recs[0]
	want := map[string]any{
		"status":         "rejected",
		"overage_status": "rejected",
		"window":         "seven_day",
		"agent_session":  "s1",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v", k, rec[k], v)
		}
	}
	s, _ := rec["resets_at"].(string)
	resetsAt, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || !resetsAt.Equal(time.Unix(1796040000, 0)) {
		t.Errorf("resets_at = %v, want %v", rec["resets_at"], time.Unix(1796040000, 0))
	}
}

func TestRateLimitEventWithoutResetTime(t *testing.T) {
	buf := captureLogs(t)
	newLogTestSession(t).handleReadLoopLine(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"seven_day"}}`)

	recs := logRecords(t, buf, "claude usage limit")
	if len(recs) != 1 {
		t.Fatalf("got %d usage limit lines, want 1", len(recs))
	}
	if _, ok := recs[0]["resets_at"]; ok {
		t.Errorf("resets_at present without resetsAt in the event: %v", recs[0])
	}
}

func TestRateLimitEventRepeatsAreAllLogged(t *testing.T) {
	buf := captureLogs(t)
	cs := newLogTestSession(t)
	line := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","rateLimitType":"seven_day","utilization":0.89}}`
	for range 4 {
		cs.handleReadLoopLine(line)
	}

	recs := logRecords(t, buf, "claude usage limit")
	if len(recs) != 4 {
		t.Fatalf("got %d usage limit lines, want 4", len(recs))
	}
	for _, rec := range recs {
		if rec["level"] != "WARN" {
			t.Errorf("level = %v, want WARN", rec["level"])
		}
	}
}

func TestHandleResultLogsFailedTurn(t *testing.T) {
	long := strings.Repeat("x", 500)
	cases := []struct {
		name      string
		raw       map[string]any
		wantError string
	}{
		{
			name:      "is_error with result text",
			raw:       map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": long},
			wantError: long[:200],
		},
		{
			name:      "error subtype without result uses errors",
			raw:       map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "errors": []any{"boom", "later"}},
			wantError: "boom",
		},
		{
			name:      "error subtype without is_error",
			raw:       map[string]any{"type": "result", "subtype": "error_max_turns", "is_error": false},
			wantError: "",
		},
		{
			name:      "multi-byte text is cut on whole characters",
			raw:       map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": strings.Repeat("ü", 300)},
			wantError: strings.Repeat("ü", 200),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			cs := newLogTestSession(t)
			cs.handleResult(tc.raw)

			recs := logRecords(t, buf, "claude turn failed")
			if len(recs) != 1 {
				t.Fatalf("got %d turn failed lines, want 1; logs:\n%s", len(recs), buf)
			}
			rec := recs[0]
			if rec["level"] != "ERROR" {
				t.Errorf("level = %v, want ERROR", rec["level"])
			}
			if rec["subtype"] != tc.raw["subtype"] {
				t.Errorf("subtype = %v, want %v", rec["subtype"], tc.raw["subtype"])
			}
			if rec["agent_session"] != "s1" {
				t.Errorf("agent_session = %v, want s1", rec["agent_session"])
			}
			if got, _ := rec["error"].(string); got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
		})
	}
}

func TestHandleResultFailedTurnKeepsReply(t *testing.T) {
	captureLogs(t)
	cs := newLogTestSession(t)
	long := strings.Repeat("x", 500)
	cs.handleResult(map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": long})

	select {
	case evt := <-cs.events:
		if evt.Content != long {
			t.Errorf("reply length = %d, want the full %d characters", len(evt.Content), len(long))
		}
		if !evt.Done {
			t.Error("Done = false, want true")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for EventResult")
	}
}

func TestHandleResultWithoutFailureLogsNothing(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
	}{
		{"success", map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "done"}},
		{"compact", map[string]any{"type": "result", "subtype": "compact"}},
		{"compaction", map[string]any{"type": "result", "subtype": "compaction"}},
		{"compact with is_error", map[string]any{"type": "result", "subtype": "compact", "is_error": true, "result": "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			newLogTestSession(t).handleResult(tc.raw)
			if recs := logRecords(t, buf, "claude turn failed"); len(recs) != 0 {
				t.Errorf("got turn failed lines, want none: %v", recs)
			}
		})
	}
}

func TestNewClaudeSession_RunAsUserKeepsCCEnv(t *testing.T) {
	binDir := t.TempDir()
	envOut := filepath.Join(t.TempDir(), "env.out")
	claude := "#!/bin/sh\nenv > " + testShellQuote(envOut) + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	sudo := installFakeSudo(t, "exec", binDir)
	t.Setenv("CC_TEST_SECRET", "s3cret")

	cs, err := newClaudeSession(context.Background(), t.TempDir(), "claude", nil, "", "", "", "", "", "", "", nil, nil, nil,
		[]string{"CC_PROJECT=proj", "CC_SESSION_KEY=teams:c:u", "CC_DATA_DIR=/var/lib/cc"}, "", false,
		core.SpawnOptions{RunAsUser: "target"}, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	deadline := time.Now().Add(5 * time.Second)
	var env []byte
	for len(env) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("fake claude never ran; sudo log:\n%s", sudo.calls(t))
		}
		time.Sleep(20 * time.Millisecond)
		env, _ = os.ReadFile(envOut)
	}
	for _, want := range []string{"CC_PROJECT=proj", "CC_SESSION_KEY=teams:c:u", "CC_DATA_DIR=/var/lib/cc"} {
		if !strings.Contains(string(env), want+"\n") {
			t.Errorf("agent env misses %s:\n%s", want, env)
		}
	}
	if strings.Contains(string(env), "s3cret") {
		t.Errorf("secret crossed sudo:\n%s", env)
	}
	spawned := false
	for _, line := range strings.Split(sudo.calls(t), "\n") {
		if !strings.Contains(line, " claude ") {
			continue
		}
		spawned = true
		_, rest, _ := strings.Cut(line, "--preserve-env=")
		list, _, _ := strings.Cut(rest, " ")
		preserved := strings.Split(list, ",")
		for _, name := range []string{"CC_PROJECT", "CC_SESSION_KEY", "CC_DATA_DIR"} {
			if !slices.Contains(preserved, name) {
				t.Errorf("--preserve-env misses %s: %s", name, line)
			}
		}
	}
	if !spawned {
		t.Fatalf("no claude spawn in sudo log:\n%s", sudo.calls(t))
	}
}
