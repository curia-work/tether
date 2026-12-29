package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/curia-work/tether/agent/internal/client"
	"github.com/curia-work/tether/agent/internal/config"
	"github.com/curia-work/tether/agent/internal/service"
)

func TestCLIVersionAndHelp(t *testing.T) {
	var out, errBuf bytes.Buffer
	if err := run([]string{"version"}, &out, &errBuf); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	if !strings.Contains(out.String(), "protocol v1") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	origCommit := Commit
	Commit = "abc1234"
	out.Reset()
	if err := run([]string{"version"}, &out, &errBuf); err != nil {
		Commit = origCommit
		t.Fatalf("version with commit failed: %v", err)
	}
	Commit = origCommit
	if !strings.Contains(out.String(), "commit abc1234") || !strings.Contains(out.String(), "protocol v1") {
		t.Fatalf("unexpected version output with commit: %q", out.String())
	}

	out.Reset()
	if err := run([]string{"--help"}, &out, &errBuf); err != nil {
		t.Fatalf("--help failed: %v", err)
	}
	if !strings.Contains(out.String(), "tether <command>") {
		t.Fatalf("unexpected help output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"login", "--help"}, &out, &errBuf); err != nil {
		t.Fatalf("login --help failed: %v", err)
	}
	if !strings.Contains(errBuf.String(), config.DefaultGatewayURL) {
		t.Fatalf("expected login --help to show default %s, got:\n%s", config.DefaultGatewayURL, errBuf.String())
	}

	out.Reset()
	if err := run([]string{"service", "--help"}, &out, &errBuf); err != nil {
		t.Fatalf("service --help failed: %v", err)
	}
	if !strings.Contains(out.String(), "tether service install") {
		t.Fatalf("unexpected service help output: %q", out.String())
	}

	if err := run([]string{"unknown-cmd"}, &out, &errBuf); err == nil {
		t.Fatalf("expected error on unknown command")
	}
}

func TestExitCodeForError(t *testing.T) {
	if got := exitCodeForError(nil); got != 0 {
		t.Fatalf("expected exit code 0 for nil, got %d", got)
	}
	if got := exitCodeForError(errors.New("generic failure")); got != 1 {
		t.Fatalf("expected exit code 1 for generic error, got %d", got)
	}

	fatalErrors := []error{
		client.ErrUnauthorized,
		client.ErrDeviceRevoked,
		client.ErrSessionSuperseded,
		client.ErrProtocolFatal,
		fmt.Errorf("wrapped: %w", client.ErrDeviceRevoked),
	}
	for _, err := range fatalErrors {
		if got := exitCodeForError(err); got != service.FatalExitCode {
			t.Fatalf("expected fatal exit code %d for %v, got %d", service.FatalExitCode, err, got)
		}
	}
}

func TestResolveLoginGatewayURLPrecedence(t *testing.T) {
	if got := resolveLoginGatewayURL("", "", "", ""); got != config.DefaultGatewayURL {
		t.Fatalf("default gateway mismatch: got %q, want %q", got, config.DefaultGatewayURL)
	}
	if got := resolveLoginGatewayURL("", "", "", "https://saved.example.com"); got != "https://saved.example.com" {
		t.Fatalf("saved gateway mismatch: got %q", got)
	}
	if got := resolveLoginGatewayURL("", "", "https://env.example.com", "https://saved.example.com"); got != "https://env.example.com" {
		t.Fatalf("env gateway mismatch: got %q", got)
	}
	if got := resolveLoginGatewayURL("", "https://flag.example.com", "https://env.example.com", "https://saved.example.com"); got != "https://flag.example.com" {
		t.Fatalf("gateway flag mismatch: got %q", got)
	}
	if got := resolveLoginGatewayURL("https://server.example.com", "https://flag.example.com", "https://env.example.com", "https://saved.example.com"); got != "https://server.example.com" {
		t.Fatalf("server flag mismatch: got %q", got)
	}
}

func TestRepeatedDirListFlag(t *testing.T) {
	var dirs dirListFlag
	if err := dirs.Set("/tmp/a"); err != nil {
		t.Fatalf("Set 1: %v", err)
	}
	if err := dirs.Set("web=/tmp/b"); err != nil {
		t.Fatalf("Set 2: %v", err)
	}
	if len(dirs) != 2 || dirs[0] != "/tmp/a" || dirs[1] != "web=/tmp/b" {
		t.Fatalf("unexpected dirListFlag values: %#v", dirs)
	}
	if err := dirs.Set("   "); err == nil {
		t.Fatalf("expected error on blank --dir value")
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"up", "--help"}, &out, &errBuf); err != nil {
		t.Fatalf("up --help failed: %v", err)
	}
	if !strings.Contains(errBuf.String(), "repeatable") {
		t.Fatalf("expected repeatable --dir help in up --help, got:\n%s", errBuf.String())
	}
}

func TestCuriaCLIFlagsValidationAndDefaultGateway(t *testing.T) {
	if config.DefaultGatewayURL != "https://tether.curia.work" {
		t.Fatalf("expected DefaultGatewayURL https://tether.curia.work, got %q", config.DefaultGatewayURL)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"up", "--curia-bin", "/usr/bin/curia"}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "--curia-bin requires --curia") {
		t.Fatalf("expected --curia-bin without --curia to fail, got err=%v", err)
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"service", "install", "--curia-bin", "/usr/bin/curia"}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "--curia-bin requires --curia") {
		t.Fatalf("expected service install --curia-bin without --curia to fail, got err=%v", err)
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"up", "--help"}, &out, &errBuf); err != nil {
		t.Fatalf("up --help failed: %v", err)
	}
	if !strings.Contains(errBuf.String(), "-curia") {
		t.Fatalf("expected up --help to mention --curia, got:\n%s", errBuf.String())
	}
}

func TestResolveCuriaBinFlagResolvesRelativePathToAbsolute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable permission bit test requires Unix")
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	fakeCuria := filepath.Join(binDir, "curia")
	if err := os.WriteFile(fakeCuria, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake curia: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	// 1. Disabled --curia with --curia-bin fails.
	if _, err := resolveCuriaBinFlag(false, "./bin/curia"); err == nil || !strings.Contains(err.Error(), "--curia-bin requires --curia") {
		t.Fatalf("expected --curia-bin without --curia to fail, got %v", err)
	}

	// 2. Enabled --curia with empty --curia-bin returns empty string.
	if got, err := resolveCuriaBinFlag(true, "   "); err != nil || got != "" {
		t.Fatalf("expected empty curia-bin to succeed as empty, got (%q, %v)", got, err)
	}

	// 3. Relative --curia-bin path is converted to an absolute path for systemd/launchd service specs.
	gotRel, err := resolveCuriaBinFlag(true, "./bin/curia")
	if err != nil {
		t.Fatalf("resolveCuriaBinFlag(./bin/curia) failed: %v", err)
	}
	if !filepath.IsAbs(gotRel) {
		t.Fatalf("expected absolute path, got %q", gotRel)
	}
	wantAbs, err := filepath.Abs(fakeCuria)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if gotRel != wantAbs {
		t.Fatalf("resolved relative curia-bin mismatch: got %q, want %q", gotRel, wantAbs)
	}

	// 4. Bare binary name resolved from PATH is also returned as an absolute path.
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	gotPath, err := resolveCuriaBinFlag(true, "curia")
	if err != nil {
		t.Fatalf("resolveCuriaBinFlag(curia via PATH) failed: %v", err)
	}
	if !filepath.IsAbs(gotPath) || gotPath != wantAbs {
		t.Fatalf("expected absolute path %q from PATH, got %q", wantAbs, gotPath)
	}

	// 5. Verify rendered systemd unit & launchd plist embed the resolved absolute path (never ./bin/curia).
	spec := service.Spec{
		BinaryPath:   "/usr/local/bin/tether",
		Dir:          tmpDir,
		Dirs:         []string{tmpDir},
		CuriaEnabled: true,
		CuriaBin:     gotRel,
	}
	unit, err := service.RenderSystemdUnit(spec)
	if err != nil {
		t.Fatalf("RenderSystemdUnit: %v", err)
	}
	if !strings.Contains(unit, fmt.Sprintf(`"--curia" "--curia-bin" %q`, wantAbs)) {
		t.Fatalf("expected absolute --curia-bin %q in systemd unit:\n%s", wantAbs, unit)
	}
	plist, err := service.RenderLaunchdPlist(spec)
	if err != nil {
		t.Fatalf("RenderLaunchdPlist: %v", err)
	}
	if !strings.Contains(plist, fmt.Sprintf("<string>%s</string>", wantAbs)) {
		t.Fatalf("expected absolute --curia-bin %q in launchd plist:\n%s", wantAbs, plist)
	}
}
