package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/curia-work/tether/agent/internal/protocol"
)

// writeFakeCuria creates a POSIX shell fake `curia` script that records argv & stdin
// and emits deterministic responses (including an oversized output mode for truncation tests).
func writeFakeCuria(t *testing.T) (binPath string, logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake POSIX curia script test requires Unix")
	}
	dir := t.TempDir()
	binPath = filepath.Join(dir, "fake-curia")
	logPath = filepath.Join(dir, "invocations.log")

	script := fmt.Sprintf(`#!/bin/sh
set -eu
LOG=%q
printf 'ARGV:' >> "$LOG"
for arg in "$@"; do
  printf '[%%s]' "$arg" >> "$LOG"
done
printf '\n' >> "$LOG"

sub="${1:-}"
case "$sub" in
  status)
    if [ "${2:-}" = "--all" ]; then
      printf 'alpha  agy  PROGRESS  1m  working\nshelved-1  claude  SHELVED  2h  paused\n$ today: $1.20 | agy: 90%%%%'
    else
      printf 'alpha  agy  PROGRESS  1m  working\n$ today: $1.20 | agy: 90%%%%'
    fi
    ;;
  queue)
    if [ "${2:-}" = "list" ] && [ "${3:-}" = "--all" ]; then
      printf '#1 [todo] Choose auth mode\n#2 [done] Pick domain'
    else
      printf '#1 [todo] Choose auth mode'
    fi
    ;;
  notice)
    printf '#10 [notice] Review PR #2'
    ;;
  show)
    printf 'Item #%%s full details: decide on rollout strategy' "${2:-}"
    ;;
  peek)
    worker="${2:-}"
    if [ "$worker" = "big-output" ]; then
      # Emit >70 KiB of UTF-8 text (including multi-byte Chinese characters)
      i=0
      while [ "$i" -lt 2500 ]; do
        printf 'line %%04d: 协作桥接输出测试 payload 0123456789abcdef\n' "$i"
        i=$((i + 1))
      done
    else
      printf 'peek worker=%%s args=%%s %%s' "$worker" "${3:-}" "${4:-}"
    fi
    ;;
  send)
    body="$(cat)"
    printf 'STDIN:%%s\n' "$body" >> "$LOG"
    printf 'sent to %%s (queued for its own curia watch)' "${2:-}"
    ;;
  spawn)
    body="$(cat)"
    printf 'STDIN:%%s\n' "$body" >> "$LOG"
    printf 'spawned %%s in window %%s' "${2:-}" "${2:-}"
    ;;
  *)
    printf 'unexpected subcommand: %%s\n' "$sub" >&2
    exit 2
    ;;
esac
`, logPath)

	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake curia script: %v", err)
	}
	return binPath, logPath
}

func TestCuriaDisabledRejectsAllCuriaTools(t *testing.T) {
	root := t.TempDir()
	exec, err := NewLocalExecutor(root) // default: Curia.Enabled == false
	if err != nil {
		t.Fatal(err)
	}
	if exec.CuriaEnabled() {
		t.Fatalf("expected CuriaEnabled() == false by default")
	}

	calls := []protocol.ToolCallFrame{
		{CallID: "c1", Tool: protocol.ToolCuriaStatus, Args: map[string]any{}},
		{CallID: "c2", Tool: protocol.ToolCuriaPeek, Args: map[string]any{"worker": "alpha"}},
		{CallID: "c3", Tool: protocol.ToolCuriaQueueShow, Args: map[string]any{}},
		{CallID: "c4", Tool: protocol.ToolCuriaSend, Args: map[string]any{"target": "alpha", "message": "hi", "reason": "test"}},
		{CallID: "c5", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "alpha", "task": "do work", "reason": "test"}},
	}

	for _, call := range calls {
		res := exec.Execute(context.Background(), call)
		if res.OK {
			t.Fatalf("expected %s to fail when --curia is disabled", call.Tool)
		}
		if res.Error == nil || res.Error.Code != protocol.ErrCuriaNotEnabled {
			t.Fatalf("expected %s error code %s, got %+v", call.Tool, protocol.ErrCuriaNotEnabled, res.Error)
		}
		if !strings.Contains(res.Error.Message, "tether up --curia") {
			t.Fatalf("expected actionable guidance in error message, got %q", res.Error.Message)
		}
	}
}

func TestCuriaToolsWithFakeBinaryAndTruncation(t *testing.T) {
	root := t.TempDir()
	subDir := filepath.Join(root, "repo-a")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBin, logPath := writeFakeCuria(t)

	exec, err := NewLocalExecutor(root, LocalExecutorOptions{
		Curia: CuriaConfig{
			Enabled: true,
			Bin:     fakeBin,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !exec.CuriaEnabled() {
		t.Fatalf("expected CuriaEnabled() == true")
	}

	// 1. curia_status (active only)
	res := exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "st-1",
		Tool:   protocol.ToolCuriaStatus,
		Args:   map[string]any{},
	})
	if !res.OK {
		t.Fatalf("curia_status failed: %+v", res.Error)
	}
	for _, want := range []string{"## Workers & Status", "alpha", "## Decision Queue", "#1 [todo]", "## Notices / Todos", "#10 [notice]"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("curia_status output missing %q:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "shelved-1") {
		t.Fatalf("expected shelved workers excluded when include_shelved=false:\n%s", res.Text)
	}

	// 2. curia_status (include_shelved: true)
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "st-2",
		Tool:   protocol.ToolCuriaStatus,
		Args:   map[string]any{"include_shelved": true},
	})
	if !res.OK || !strings.Contains(res.Text, "shelved-1") {
		t.Fatalf("expected shelved worker in curia_status(include_shelved=true), ok=%v err=%+v text=%s", res.OK, res.Error, res.Text)
	}

	// 3. curia_peek normal
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "pk-1",
		Tool:   protocol.ToolCuriaPeek,
		Args:   map[string]any{"worker": "alpha", "lines": 25},
	})
	if !res.OK || !strings.Contains(res.Text, "peek worker=alpha args=-n 25") {
		t.Fatalf("unexpected curia_peek result: ok=%v err=%+v text=%q", res.OK, res.Error, res.Text)
	}

	// 4. curia_peek >64 KiB truncation
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "pk-big",
		Tool:   protocol.ToolCuriaPeek,
		Args:   map[string]any{"worker": "big-output"},
	})
	if !res.OK {
		t.Fatalf("curia_peek big-output failed: %+v", res.Error)
	}
	if !res.Truncated {
		t.Fatalf("expected big-output to be truncated")
	}
	if len(res.Text) > protocol.MaxToolOutputBytes {
		t.Fatalf("expected output <= %d bytes, got %d", protocol.MaxToolOutputBytes, len(res.Text))
	}
	if !strings.Contains(res.Text, "... [truncated:") {
		t.Fatalf("expected truncation notice footer")
	}

	// 5. curia_queue_show with number, default list, and include_all
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "qs-1",
		Tool:   protocol.ToolCuriaQueueShow,
		Args:   map[string]any{"number": 7},
	})
	if !res.OK || !strings.Contains(res.Text, "Item #7 full details") {
		t.Fatalf("curia_queue_show(number=7) failed: ok=%v err=%+v text=%q", res.OK, res.Error, res.Text)
	}
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "qs-2",
		Tool:   protocol.ToolCuriaQueueShow,
		Args:   map[string]any{"include_all": true},
	})
	if !res.OK || !strings.Contains(res.Text, "#2 [done]") {
		t.Fatalf("curia_queue_show(include_all=true) failed: ok=%v err=%+v text=%q", res.OK, res.Error, res.Text)
	}

	// 6. curia_send to worker with shell metacharacters safely passed via stdin
	msgPayload := "check $(whoami) && `id`; echo 'quoted'"
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "snd-1",
		Tool:   protocol.ToolCuriaSend,
		Args: map[string]any{
			"target":  "alpha",
			"message": msgPayload,
			"reason":  "send follow-up instructions",
		},
	})
	if !res.OK || !strings.Contains(res.Text, "sent to alpha") {
		t.Fatalf("curia_send to worker failed: ok=%v err=%+v text=%q", res.OK, res.Error, res.Text)
	}

	// 7. curia_spawn local (with dir inside allowed --dir root)
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "spn-1",
		Tool:   protocol.ToolCuriaSpawn,
		Args: map[string]any{
			"name":   "worker-1",
			"task":   "Run unit tests and report results",
			"dir":    "repo-a",
			"agent":  "agy",
			"reason": "spawn test worker",
		},
	})
	if !res.OK || !strings.Contains(res.Text, "spawned worker-1") {
		t.Fatalf("curia_spawn local failed: ok=%v err=%+v text=%q", res.OK, res.Error, res.Text)
	}

	// 8. curia_spawn remote (with host + remote absolute path)
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "spn-2",
		Tool:   protocol.ToolCuriaSpawn,
		Args: map[string]any{
			"name":   "remote-worker",
			"task":   "Check remote build",
			"dir":    "/home/dev/github/tether",
			"host":   "gce-dev",
			"agent":  "agy",
			"reason": "spawn remote worker",
		},
	})
	if !res.OK || !strings.Contains(res.Text, "spawned remote-worker") {
		t.Fatalf("curia_spawn remote failed: ok=%v err=%+v text=%q", res.OK, res.Error, res.Text)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake curia log: %v", err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "STDIN:"+msgPayload) {
		t.Fatalf("expected verbatim stdin delivery for curia_send, log:\n%s", logStr)
	}
	resolvedSub, _ := filepath.EvalSymlinks(subDir)
	wantSpawnArgv := fmt.Sprintf("ARGV:[spawn][worker-1][--no-wait][--dir][%s][--agent][agy]", resolvedSub)
	if !strings.Contains(logStr, wantSpawnArgv) {
		t.Fatalf("expected exact local spawn argv %q in log:\n%s", wantSpawnArgv, logStr)
	}
	wantRemoteArgv := "ARGV:[spawn][remote-worker][--no-wait][--dir][/home/dev/github/tether][--host][gce-dev][--agent][agy]"
	if !strings.Contains(logStr, wantRemoteArgv) {
		t.Fatalf("expected exact remote spawn argv %q in log:\n%s", wantRemoteArgv, logStr)
	}
}

func TestCuriaArgumentValidationAndInjectionPrevention(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	fakeFile := filepath.Join(root, "not-a-dir.txt")
	if err := os.WriteFile(fakeFile, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBin, _ := writeFakeCuria(t)

	exec, err := NewLocalExecutor(root, LocalExecutorOptions{
		Curia: CuriaConfig{Enabled: true, Bin: fakeBin},
	})
	if err != nil {
		t.Fatal(err)
	}

	badCalls := []struct {
		name     string
		call     protocol.ToolCallFrame
		wantCode protocol.ErrorCode
	}{
		{
			name:     "peek flag injection",
			call:     protocol.ToolCallFrame{CallID: "1", Tool: protocol.ToolCuriaPeek, Args: map[string]any{"worker": "--raw"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "peek shell injection",
			call:     protocol.ToolCallFrame{CallID: "2", Tool: protocol.ToolCuriaPeek, Args: map[string]any{"worker": "alpha;rm -rf /"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "peek uppercase rejected",
			call:     protocol.ToolCallFrame{CallID: "3", Tool: protocol.ToolCuriaPeek, Args: map[string]any{"worker": "Alpha"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "peek lines out of range",
			call:     protocol.ToolCallFrame{CallID: "4", Tool: protocol.ToolCuriaPeek, Args: map[string]any{"worker": "alpha", "lines": 501}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "queue_show negative number",
			call:     protocol.ToolCallFrame{CallID: "5", Tool: protocol.ToolCuriaQueueShow, Args: map[string]any{"number": -1}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "queue_show non-integer string",
			call:     protocol.ToolCallFrame{CallID: "6", Tool: protocol.ToolCuriaQueueShow, Args: map[string]any{"number": "1;id"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "send invalid target flag",
			call:     protocol.ToolCallFrame{CallID: "7", Tool: protocol.ToolCuriaSend, Args: map[string]any{"target": "--force", "message": "hi", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "send empty message",
			call:     protocol.ToolCallFrame{CallID: "8", Tool: protocol.ToolCuriaSend, Args: map[string]any{"target": "alpha", "message": "   ", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "send missing reason",
			call:     protocol.ToolCallFrame{CallID: "9", Tool: protocol.ToolCuriaSend, Args: map[string]any{"target": "alpha", "message": "hi"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "send oversized message",
			call:     protocol.ToolCallFrame{CallID: "10", Tool: protocol.ToolCuriaSend, Args: map[string]any{"target": "alpha", "message": strings.Repeat("a", maxCuriaTextBytes+1), "reason": "r"}},
			wantCode: protocol.ErrPayloadTooLarge,
		},
		{
			name:     "spawn reserved name secretary",
			call:     protocol.ToolCallFrame{CallID: "11", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "secretary", "task": "work", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "spawn invalid host flag injection",
			call:     protocol.ToolCallFrame{CallID: "12", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "w1", "task": "work", "host": "-oProxyCommand=id", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "spawn invalid agent",
			call:     protocol.ToolCallFrame{CallID: "13", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "w1", "task": "work", "agent": "agy;id", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "spawn local dir outside root",
			call:     protocol.ToolCallFrame{CallID: "14", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "w1", "task": "work", "dir": outside, "reason": "r"}},
			wantCode: protocol.ErrPathOutsideRoot,
		},
		{
			name:     "spawn local dir is a file",
			call:     protocol.ToolCallFrame{CallID: "15", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "w1", "task": "work", "dir": "not-a-dir.txt", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "spawn remote dir traversal",
			call:     protocol.ToolCallFrame{CallID: "16", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "w1", "task": "work", "host": "gce-dev", "dir": "/home/dev/../etc", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
		{
			name:     "spawn remote dir relative rejected",
			call:     protocol.ToolCallFrame{CallID: "17", Tool: protocol.ToolCuriaSpawn, Args: map[string]any{"name": "w1", "task": "work", "host": "gce-dev", "dir": "relative/path", "reason": "r"}},
			wantCode: protocol.ErrInvalidArgument,
		},
	}

	for _, tc := range badCalls {
		t.Run(tc.name, func(t *testing.T) {
			res := exec.Execute(context.Background(), tc.call)
			if res.OK {
				t.Fatalf("expected failure for %s, got OK: %q", tc.name, res.Text)
			}
			if res.Error == nil || res.Error.Code != tc.wantCode {
				t.Fatalf("expected code %s, got %+v", tc.wantCode, res.Error)
			}
		})
	}
}

func TestCuriaSendToSecretaryViaLocalDaemonHTTP(t *testing.T) {
	root := t.TempDir()
	curiaHome := t.TempDir()
	expectedToken := "test-curia-daemon-secret-token-12345"
	tokenFile := filepath.Join(curiaHome, "daemon.token")
	if err := os.WriteFile(tokenFile, []byte(expectedToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var receivedText string
	var statusToReturn = http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/secretary/chat" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receivedText = body.Text
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusToReturn)
		if statusToReturn == http.StatusConflict {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "tui_dialog_open"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"via":     "umb",
			"session": "secretary",
		})
	}))
	defer srv.Close()

	daemonInfo := map[string]any{
		"pid":        os.Getpid(),
		"host":       "127.0.0.1",
		"url":        srv.URL,
		"token_file": tokenFile,
	}
	infoBytes, _ := json.Marshal(daemonInfo)
	if err := os.WriteFile(filepath.Join(curiaHome, "daemon.json"), infoBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	exec, err := NewLocalExecutor(root, LocalExecutorOptions{
		Curia: CuriaConfig{
			Enabled:    true,
			HomeDir:    curiaHome,
			HTTPClient: srv.Client(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Successful delivery to secretary
	res := exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "sec-1",
		Tool:   protocol.ToolCuriaSend,
		Args: map[string]any{
			"target":  "secretary",
			"message": "Summarize active workers and deploy status",
			"reason":  "ask secretary for update",
		},
	})
	if !res.OK {
		t.Fatalf("curia_send(secretary) failed: %+v", res.Error)
	}
	if receivedText != "Summarize active workers and deploy status" {
		t.Fatalf("unexpected text delivered to daemon: %q", receivedText)
	}
	if !strings.Contains(res.Text, "via umb") {
		t.Fatalf("unexpected response text: %q", res.Text)
	}

	// 2. 409 Conflict handling
	statusToReturn = http.StatusConflict
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "sec-2",
		Tool:   protocol.ToolCuriaSend,
		Args: map[string]any{
			"target":  "secretary",
			"message": "ping",
			"reason":  "test conflict",
		},
	})
	if res.OK || res.Error == nil || !strings.Contains(res.Error.Message, "tui_dialog_open") {
		t.Fatalf("expected 409 conflict error, got ok=%v err=%+v", res.OK, res.Error)
	}

	// 3. Reject non-loopback daemon URL (SSRF guard)
	badInfo, _ := json.Marshal(map[string]any{
		"url":        "http://169.254.169.254:17830",
		"token_file": tokenFile,
	})
	if err := os.WriteFile(filepath.Join(curiaHome, "daemon.json"), badInfo, 0o600); err != nil {
		t.Fatal(err)
	}
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "sec-3",
		Tool:   protocol.ToolCuriaSend,
		Args: map[string]any{
			"target":  "secretary",
			"message": "ping",
			"reason":  "test ssrf",
		},
	})
	if res.OK || res.Error == nil || res.Error.Code != protocol.ErrCuriaUnavailable {
		t.Fatalf("expected non-loopback daemon URL to be rejected with CURIA_UNAVAILABLE, got %+v", res.Error)
	}

	// 4. Missing daemon.json returns CURIA_UNAVAILABLE
	_ = os.Remove(filepath.Join(curiaHome, "daemon.json"))
	res = exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "sec-4",
		Tool:   protocol.ToolCuriaSend,
		Args: map[string]any{
			"target":  "secretary",
			"message": "ping",
			"reason":  "test missing daemon",
		},
	})
	if res.OK || res.Error == nil || res.Error.Code != protocol.ErrCuriaUnavailable {
		t.Fatalf("expected CURIA_UNAVAILABLE when daemon.json missing, got %+v", res.Error)
	}
}

func TestCuriaMissingBinaryReturnsCuriaUnavailable(t *testing.T) {
	root := t.TempDir()
	exec, err := NewLocalExecutor(root, LocalExecutorOptions{
		Curia: CuriaConfig{
			Enabled: true,
			Bin:     filepath.Join(root, "does-not-exist-curia"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res := exec.Execute(context.Background(), protocol.ToolCallFrame{
		CallID: "missing-bin",
		Tool:   protocol.ToolCuriaStatus,
		Args:   map[string]any{},
	})
	if res.OK || res.Error == nil || res.Error.Code != protocol.ErrCuriaUnavailable {
		t.Fatalf("expected CURIA_UNAVAILABLE for missing binary, got %+v", res.Error)
	}
}
