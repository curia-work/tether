package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/tether/agent/internal/protocol"
)

const (
	defaultCuriaBin           = "curia"
	defaultCuriaPeekLines     = 40
	maxCuriaPeekLines         = 500
	maxCuriaQueueNumber       = 999999
	maxCuriaTextBytes         = 65536
	maxCuriaDirBytes          = 512
	maxCuriaSubprocessOutCap  = 256 * 1024 // cap subprocess stdout/stderr before 64 KiB protocol truncation
	maxCuriaErrDetailBytes    = 8 * 1024   // cap non-zero exit error detail in ProtocolError.Message
	defaultCuriaDaemonTimeout = 15 * time.Second
)

var (
	// Matches Curia's canonical ValidWorkerNameRE (`^[a-z0-9][a-z0-9-]{0,31}$`).
	validCuriaWorkerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	validCuriaHostRE       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	validCuriaAgentRE      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,31}$`)
)

// CuriaConfig configures optional Tether x Curia bridge execution on the local Agent.
type CuriaConfig struct {
	Enabled    bool
	Bin        string
	HomeDir    string       // Optional override for $CURIA_HOME (defaults to $CURIA_HOME or ~/.curia)
	HTTPClient *http.Client // Optional HTTP client for local daemon API calls
}

type curiaDaemonInfo struct {
	PID       int    `json:"pid"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	URL       string `json:"url"`
	TokenFile string `json:"token_file"`
}

// limitedBuffer caps captured bytes from subprocesses to prevent unbounded memory growth.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

func (e *LocalExecutor) requireCuriaEnabled(tool protocol.ToolName) error {
	if !e.curia.Enabled {
		return &protocol.ProtocolError{
			Code: protocol.ErrCuriaNotEnabled,
			Message: fmt.Sprintf(
				"Curia bridge is not enabled on this machine (cannot run %q). Restart Tether with `tether up --curia` (or `tether service install --curia`).",
				tool,
			),
		}
	}
	return nil
}

func (e *LocalExecutor) resolveCuriaBin() string {
	if bin := strings.TrimSpace(e.curia.Bin); bin != "" {
		return bin
	}
	return defaultCuriaBin
}

func (e *LocalExecutor) resolveCuriaHome() string {
	if h := strings.TrimSpace(e.curia.HomeDir); h != "" {
		return h
	}
	if h := strings.TrimSpace(os.Getenv("CURIA_HOME")); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".curia"
	}
	return filepath.Join(home, ".curia")
}

func isValidCuriaWorkerName(name string) bool {
	return validCuriaWorkerNameRE.MatchString(name)
}

func isValidCuriaTarget(target string) bool {
	return target == "secretary" || isValidCuriaWorkerName(target)
}

func validateRemoteCuriaDir(dir string) error {
	if dir == "" {
		return nil
	}
	if len(dir) > maxCuriaDirBytes {
		return &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("dir exceeds maximum length of %d bytes", maxCuriaDirBytes),
		}
	}
	if strings.ContainsAny(dir, "\x00\r\n") {
		return &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "dir must not contain control characters",
		}
	}
	if strings.HasPrefix(dir, "-") {
		return &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "dir must not start with '-'",
		}
	}
	if !strings.HasPrefix(dir, "/") && !strings.HasPrefix(dir, "~/") && dir != "~" {
		return &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "remote dir must be an absolute path starting with '/' or '~/'",
		}
	}
	for _, seg := range strings.Split(dir, "/") {
		if seg == ".." {
			return &protocol.ProtocolError{
				Code:    protocol.ErrInvalidArgument,
				Message: "remote dir must not contain '..' traversal segments",
			}
		}
	}
	return nil
}

func (e *LocalExecutor) validateSpawnDir(dir, host string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxCuriaDirBytes {
		return "", &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("dir exceeds maximum length of %d bytes", maxCuriaDirBytes),
		}
	}
	if strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "dir must not contain control characters",
		}
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "dir must not start with '-'",
		}
	}
	if host != "" {
		if err := validateRemoteCuriaDir(trimmed); err != nil {
			return "", err
		}
		return trimmed, nil
	}

	resolved, _, err := e.guard.ResolveExisting("", trimmed)
	if err != nil {
		return "", err
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		return "", mapOSError(statErr, trimmed)
	}
	if !info.IsDir() {
		return "", &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("dir %q is not a directory", trimmed),
		}
	}
	return resolved, nil
}

func (e *LocalExecutor) runCuriaCmd(ctx context.Context, stdinText string, args ...string) (string, error) {
	bin := e.resolveCuriaBin()
	cmd := exec.CommandContext(ctx, bin, args...)
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}
	// Preserve environment, explicitly propagating CURIA_HOME if configured in CuriaConfig.
	if h := strings.TrimSpace(e.curia.HomeDir); h != "" {
		cmd.Env = append(os.Environ(), "CURIA_HOME="+h)
	}

	stdout := &limitedBuffer{limit: maxCuriaSubprocessOutCap}
	stderr := &limitedBuffer{limit: maxCuriaSubprocessOutCap}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", &protocol.ProtocolError{
					Code:    protocol.ErrToolTimeout,
					Message: fmt.Sprintf("curia %s timed out", firstArgOrEmpty(args)),
				}
			}
			return "", &protocol.ProtocolError{
				Code:    protocol.ErrToolCancelled,
				Message: fmt.Sprintf("curia %s cancelled", firstArgOrEmpty(args)),
			}
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return "", &protocol.ProtocolError{
				Code:    protocol.ErrCuriaUnavailable,
				Message: fmt.Sprintf("curia binary %q not found; install curia or specify --curia-bin", bin),
			}
		}
		if errors.Is(err, os.ErrPermission) {
			return "", &protocol.ProtocolError{
				Code:    protocol.ErrPermissionDenied,
				Message: fmt.Sprintf("permission denied executing curia binary %q: %v", bin, err),
			}
		}

		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			detail = err.Error()
		}
		detail, _, _ = protocol.TruncateOutput(detail, maxCuriaErrDetailBytes)
		return "", &protocol.ProtocolError{
			Code:    protocol.ErrInternalError,
			Message: fmt.Sprintf("curia %s failed: %s", firstArgOrEmpty(args), detail),
		}
	}

	out := strings.TrimSpace(stdout.String())
	if out == "" {
		out = strings.TrimSpace(stderr.String())
	}
	return out, nil
}

func firstArgOrEmpty(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func (e *LocalExecutor) execCuriaStatus(ctx context.Context, rawArgs map[string]any) (toolOutput, error) {
	if err := e.requireCuriaEnabled(protocol.ToolCuriaStatus); err != nil {
		return toolOutput{}, err
	}
	var args protocol.CuriaStatusArgs
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolOutput{}, err
	}

	statusArgs := []string{"status", "--active"}
	if args.IncludeShelved {
		statusArgs = []string{"status", "--all"}
	}

	statusOut, err := e.runCuriaCmd(ctx, "", statusArgs...)
	if err != nil {
		return toolOutput{}, err
	}

	queueOut, queueErr := e.runCuriaCmd(ctx, "", "queue", "list")
	if queueErr != nil {
		queueOut = fmt.Sprintf("(unavailable: %s)", queueErr.Error())
	} else if queueOut == "" {
		queueOut = "(empty)"
	}

	noticeOut, noticeErr := e.runCuriaCmd(ctx, "", "notice", "list")
	if noticeErr != nil {
		noticeOut = fmt.Sprintf("(unavailable: %s)", noticeErr.Error())
	} else if noticeOut == "" {
		noticeOut = "(empty)"
	}

	if statusOut == "" {
		statusOut = "(no active workers)"
	}

	var b strings.Builder
	b.WriteString("## Workers & Status\n")
	b.WriteString(statusOut)
	b.WriteString("\n\n## Decision Queue\n")
	b.WriteString(queueOut)
	b.WriteString("\n\n## Notices / Todos\n")
	b.WriteString(noticeOut)

	return toolOutput{
		text: b.String(),
		data: map[string]any{
			"include_shelved": args.IncludeShelved,
		},
	}, nil
}

func (e *LocalExecutor) execCuriaPeek(ctx context.Context, rawArgs map[string]any) (toolOutput, error) {
	if err := e.requireCuriaEnabled(protocol.ToolCuriaPeek); err != nil {
		return toolOutput{}, err
	}
	var args protocol.CuriaPeekArgs
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolOutput{}, err
	}

	workerName := strings.TrimSpace(args.Worker)
	if !isValidCuriaWorkerName(workerName) {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("invalid worker name %q: must match ^[a-z0-9][a-z0-9-]{0,31}$", args.Worker),
		}
	}

	lines := defaultCuriaPeekLines
	if hasArg(rawArgs, "lines") {
		if args.Lines < 1 || args.Lines > maxCuriaPeekLines {
			return toolOutput{}, &protocol.ProtocolError{
				Code:    protocol.ErrInvalidArgument,
				Message: fmt.Sprintf("lines must be an integer between 1 and %d", maxCuriaPeekLines),
			}
		}
		lines = args.Lines
	}

	out, err := e.runCuriaCmd(ctx, "", "peek", workerName, "-n", strconv.Itoa(lines))
	if err != nil {
		return toolOutput{}, err
	}
	if out == "" {
		out = fmt.Sprintf("(no output for worker %q)", workerName)
	}
	return toolOutput{
		text: out,
		data: map[string]any{
			"worker": workerName,
			"lines":  lines,
		},
	}, nil
}

func (e *LocalExecutor) execCuriaQueueShow(ctx context.Context, rawArgs map[string]any) (toolOutput, error) {
	if err := e.requireCuriaEnabled(protocol.ToolCuriaQueueShow); err != nil {
		return toolOutput{}, err
	}
	var args protocol.CuriaQueueShowArgs
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolOutput{}, err
	}

	if args.Number != nil {
		if *args.Number < 1 || *args.Number > maxCuriaQueueNumber {
			return toolOutput{}, &protocol.ProtocolError{
				Code:    protocol.ErrInvalidArgument,
				Message: fmt.Sprintf("number must be an integer between 1 and %d", maxCuriaQueueNumber),
			}
		}
		numStr := strconv.Itoa(*args.Number)
		out, err := e.runCuriaCmd(ctx, "", "show", numStr)
		if err != nil {
			return toolOutput{}, err
		}
		if out == "" {
			out = fmt.Sprintf("(item #%d is empty)", *args.Number)
		}
		return toolOutput{
			text: out,
			data: map[string]any{
				"number": *args.Number,
			},
		}, nil
	}

	cmdArgs := []string{"queue", "list"}
	if args.IncludeAll {
		cmdArgs = append(cmdArgs, "--all")
	}
	out, err := e.runCuriaCmd(ctx, "", cmdArgs...)
	if err != nil {
		return toolOutput{}, err
	}
	if out == "" {
		out = "(queue is empty)"
	}
	return toolOutput{
		text: out,
		data: map[string]any{
			"include_all": args.IncludeAll,
		},
	}, nil
}

func (e *LocalExecutor) execCuriaSend(ctx context.Context, rawArgs map[string]any) (toolOutput, error) {
	if err := e.requireCuriaEnabled(protocol.ToolCuriaSend); err != nil {
		return toolOutput{}, err
	}
	var args protocol.CuriaSendArgs
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolOutput{}, err
	}

	target := strings.TrimSpace(args.Target)
	if !isValidCuriaTarget(target) {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("invalid target %q: must be 'secretary' or a valid worker name (^[a-z0-9][a-z0-9-]{0,31}$)", args.Target),
		}
	}
	if strings.TrimSpace(args.Reason) == "" {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "reason is required for curia_send",
		}
	}
	if strings.TrimSpace(args.Message) == "" {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "message must not be empty",
		}
	}
	if len(args.Message) > maxCuriaTextBytes {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrPayloadTooLarge,
			Message: fmt.Sprintf("message exceeds maximum allowed size of %d bytes", maxCuriaTextBytes),
		}
	}

	if target == "secretary" {
		return e.sendToCuriaSecretary(ctx, args.Message)
	}

	out, err := e.runCuriaCmd(ctx, args.Message, "send", target)
	if err != nil {
		return toolOutput{}, err
	}
	if out == "" {
		out = fmt.Sprintf("sent message to worker %q", target)
	}
	return toolOutput{
		text: out,
		data: map[string]any{
			"target": target,
			"via":    "cli",
		},
	}, nil
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (e *LocalExecutor) sendToCuriaSecretary(ctx context.Context, message string) (toolOutput, error) {
	home := e.resolveCuriaHome()
	daemonJSONPath := filepath.Join(home, "daemon.json")
	rawInfo, err := os.ReadFile(daemonJSONPath)
	if err != nil {
		return toolOutput{}, &protocol.ProtocolError{
			Code: protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf(
				"Curia daemon is not running (missing %s). Start it on this machine with `curia daemon start` to message the secretary.",
				daemonJSONPath,
			),
		}
	}

	var info curiaDaemonInfo
	if err := json.Unmarshal(rawInfo, &info); err != nil {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf("invalid Curia daemon discovery file %s: %v", daemonJSONPath, err),
		}
	}
	if info.PID <= 0 || !isProcessAlive(info.PID) {
		return toolOutput{}, &protocol.ProtocolError{
			Code: protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf(
				"Curia daemon discovery file %s refers to non-running pid %d; restart daemon with `curia daemon start`",
				daemonJSONPath, info.PID,
			),
		}
	}

	baseURL := strings.TrimSpace(info.URL)
	if baseURL == "" {
		host := strings.TrimSpace(info.Host)
		if host == "" {
			host = "127.0.0.1"
		}
		port := info.Port
		if port <= 0 {
			port = 17830
		}
		baseURL = fmt.Sprintf("http://%s:%d", host, port)
	}
	parsedURL, err := url.Parse(baseURL)
	if err != nil ||
		parsedURL.Scheme != "http" ||
		parsedURL.Host == "" ||
		parsedURL.User != nil ||
		parsedURL.Opaque != "" ||
		parsedURL.RawQuery != "" ||
		parsedURL.Fragment != "" ||
		!isLoopbackHostname(parsedURL.Hostname()) {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf("refusing non-loopback or invalid Curia daemon URL %q", baseURL),
		}
	}

	tokenPath := strings.TrimSpace(info.TokenFile)
	if tokenPath == "" {
		tokenPath = filepath.Join(home, "daemon.token")
	}
	rawTok, err := os.ReadFile(tokenPath)
	if err != nil {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf("cannot read Curia daemon token at %s: %v", tokenPath, err),
		}
	}
	token := strings.TrimSpace(string(rawTok))
	if token == "" {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf("Curia daemon token at %s is empty", tokenPath),
		}
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/api/secretary/chat"
	payload, err := json.Marshal(map[string]any{
		"text": message,
	})
	if err != nil {
		return toolOutput{}, err
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, defaultCuriaDaemonTimeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return toolOutput{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	hc := e.curia.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: defaultCuriaDaemonTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return toolOutput{}, &protocol.ProtocolError{
					Code:    protocol.ErrToolTimeout,
					Message: "timed out delivering message to Curia secretary",
				}
			}
			return toolOutput{}, &protocol.ProtocolError{
				Code:    protocol.ErrToolCancelled,
				Message: "cancelled delivering message to Curia secretary",
			}
		}
		return toolOutput{}, &protocol.ProtocolError{
			Code: protocol.ErrCuriaUnavailable,
			Message: fmt.Sprintf(
				"cannot reach Curia daemon at %s (%v). Ensure `curia daemon start` is running on this machine.",
				baseURL, err,
			),
		}
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxToolOutputBytes))
	var respObj map[string]any
	_ = json.Unmarshal(bodyBytes, &respObj)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrPermissionDenied,
			Message: fmt.Sprintf("Curia daemon rejected request (HTTP %d); check %s", resp.StatusCode, tokenPath),
		}
	}
	if resp.StatusCode == http.StatusConflict {
		detail := strings.TrimSpace(string(bodyBytes))
		if msg, ok := respObj["error"].(string); ok && strings.TrimSpace(msg) != "" {
			detail = msg
		} else if reason, ok := respObj["reason"].(string); ok && strings.TrimSpace(reason) != "" {
			detail = reason
		}
		detail, _, _ = protocol.TruncateOutput(detail, maxCuriaErrDetailBytes)
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInternalError,
			Message: fmt.Sprintf("Curia secretary is busy or blocked by TUI guard (HTTP 409): %s", detail),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(bodyBytes))
		if msg, ok := respObj["error"].(string); ok && strings.TrimSpace(msg) != "" {
			detail = msg
		}
		detail, _, _ = protocol.TruncateOutput(detail, maxCuriaErrDetailBytes)
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInternalError,
			Message: fmt.Sprintf("Curia daemon /api/secretary/chat returned HTTP %d: %s", resp.StatusCode, detail),
		}
	}

	via, _ := respObj["via"].(string)
	if via == "" {
		via = "daemon"
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "Delivered message to Curia secretary (via %s).", via)
	if auto, ok := respObj["secretary_autostart"].(bool); ok && auto {
		summary.WriteString(" Secretary auto-start triggered.")
	}
	return toolOutput{
		text: summary.String(),
		data: map[string]any{
			"target": "secretary",
			"via":    via,
		},
	}, nil
}

func (e *LocalExecutor) execCuriaSpawn(ctx context.Context, rawArgs map[string]any) (toolOutput, error) {
	if err := e.requireCuriaEnabled(protocol.ToolCuriaSpawn); err != nil {
		return toolOutput{}, err
	}
	var args protocol.CuriaSpawnArgs
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolOutput{}, err
	}

	name := strings.TrimSpace(args.Name)
	if !isValidCuriaWorkerName(name) || name == "secretary" {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("invalid worker name %q: must match ^[a-z0-9][a-z0-9-]{0,31}$ and must not be 'secretary'", args.Name),
		}
	}
	if strings.TrimSpace(args.Reason) == "" {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "reason is required for curia_spawn",
		}
	}
	if strings.TrimSpace(args.Task) == "" {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: "task must not be empty",
		}
	}
	if len(args.Task) > maxCuriaTextBytes {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrPayloadTooLarge,
			Message: fmt.Sprintf("task exceeds maximum allowed size of %d bytes", maxCuriaTextBytes),
		}
	}

	host := strings.TrimSpace(args.Host)
	if host != "" && !validCuriaHostRE.MatchString(host) {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("invalid host %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$", args.Host),
		}
	}

	agentName := strings.TrimSpace(args.Agent)
	if agentName != "" && !validCuriaAgentRE.MatchString(agentName) {
		return toolOutput{}, &protocol.ProtocolError{
			Code:    protocol.ErrInvalidArgument,
			Message: fmt.Sprintf("invalid agent %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,31}$", args.Agent),
		}
	}

	resolvedDir, err := e.validateSpawnDir(args.Dir, host)
	if err != nil {
		return toolOutput{}, err
	}

	cmdArgs := []string{"spawn", name, "--no-wait"}
	if resolvedDir != "" {
		cmdArgs = append(cmdArgs, "--dir", resolvedDir)
	}
	if host != "" {
		cmdArgs = append(cmdArgs, "--host", host)
	}
	if agentName != "" {
		cmdArgs = append(cmdArgs, "--agent", agentName)
	}

	out, err := e.runCuriaCmd(ctx, args.Task, cmdArgs...)
	if err != nil {
		return toolOutput{}, err
	}
	if out == "" {
		out = fmt.Sprintf("spawned Curia worker %q", name)
	}

	data := map[string]any{
		"name": name,
	}
	if resolvedDir != "" {
		data["dir"] = resolvedDir
	}
	if host != "" {
		data["host"] = host
	}
	if agentName != "" {
		data["agent"] = agentName
	}

	return toolOutput{
		text: out,
		data: data,
	}, nil
}
