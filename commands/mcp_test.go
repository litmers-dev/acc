package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestInstallSnippets(t *testing.T) {
	for _, client := range []string{"claude", "codex", "cursor", "orca"} {
		raw := invoke(t, "", true, "mcp", "install", client)
		var result map[string]string
		if json.Unmarshal([]byte(raw), &result) != nil || result["client"] != client {
			t.Fatal("client mismatch")
		}
		line := result["snippet"]
		switch client {
		case "claude", "codex":
			if !strings.HasPrefix(line, client+" mcp add ") || !strings.HasSuffix(line, "-- acc mcp serve") {
				t.Fatal("incorrect install command")
			}
		default:
			var config struct {
				MCPServers map[string]struct {
					Command string
					Args    []string
				}
			}
			if json.Unmarshal([]byte(line), &config) != nil || config.MCPServers["acc"].Command != "acc" || strings.Join(config.MCPServers["acc"].Args, " ") != "mcp serve" {
				t.Fatal("invalid MCP config")
			}
		}
	}
	invoke(t, "", false, "mcp", "install", "private-detail")
	invoke(t, "", true, "run", "--help")
	invoke(t, "", false, "usage", "--private-detail")
}

func TestMCPStdio(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	var out, diag bytes.Buffer
	serve := func() int {
		return Execute([]string{"mcp", "serve"}, strings.NewReader("request\n"), &out, &diag, nil, nil)
	}
	if serve() == 0 || out.Len() != 0 || !strings.Contains(diag.String(), "beside acc or on PATH") {
		t.Fatal("missing binary needs installation instructions on stderr")
	}
	diag.Reset()
	binary := filepath.Join(dir, "acc-mcp")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nread -r line\necho \"$line\"\necho diagnostic >&2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if serve() != 0 || out.String() != "request\n" || diag.String() != "diagnostic\n" {
		t.Fatal("stdio contamination")
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if serve() == 0 {
		t.Fatal("lost child failure")
	}
}

func TestMCPAbsoluteLaunch(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix release binaries")
	}
	home, cwd, bin := t.TempDir(), t.TempDir(), t.TempDir()
	install := filepath.Join(t.TempDir(), "ACC $(exit 9)")
	acc := filepath.Join(install, "acc")
	if output, err := exec.Command("go", "build", "-p", "2", "-o", acc, "..").CombinedOutput(); err != nil {
		t.Fatalf("build acc: %v\n%s", err, output)
	}
	writeHelper := func(dir, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "acc-mcp"), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const request = `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	run := func(path string) (*os.ProcessState, string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, acc, "mcp", "serve")
		cmd.Dir = cwd
		cmd.Env = []string{"HOME=" + home, "PATH=" + path, "GODEBUG=execerrdot=0", "ACC_TOKEN=private-detail"}
		var out, diag bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(request), &out, &diag
		if err := cmd.Run(); err != nil && (cmd.ProcessState == nil || ctx.Err() != nil) {
			t.Fatal(err)
		}
		if strings.Contains(out.String()+diag.String(), "private-detail") {
			t.Fatal("launcher exposed environment")
		}
		return cmd.ProcessState, out.String(), diag.String()
	}

	writeHelper(cwd, "echo unsafe")
	if state, out, diag := run("."); state.Success() || out != "" || !strings.Contains(diag, "install") {
		t.Fatal("accepted a working-directory executable")
	}
	helper := filepath.Join(install, "acc-mcp")
	if err := os.Symlink(acc, helper); err != nil {
		t.Fatal(err)
	}
	if state, out, diag := run(bin); state.Success() || out != "" || !strings.Contains(diag, "points to acc") {
		t.Fatal("accepted a recursive helper")
	}
	if err := os.Remove(helper); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helper, []byte("echo unsafe\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if state, out, diag := run(bin); state.Success() || out != "" || !strings.Contains(diag, "cannot start") {
		t.Fatal("invalid executable must fail without a shell")
	}
	writeHelper(install, `[ "$#" = 2 ] && [ "$1" = mcp ] && [ "$2" = serve ] || exit 8
read -r line
printf '%s\n' "$line"
echo diagnostic >&2`)
	for _, shadow := range []bool{false, true} {
		if shadow {
			writeHelper(bin, "exit 9")
		}
		state, out, diag := run(bin)
		if !state.Success() || out != request || diag != "diagnostic\n" {
			t.Fatalf("incorrect sibling launch (PATH shadow=%v): %v", shadow, state)
		}
	}
	writeHelper(install, "exit 7")
	if state, out, _ := run(bin); state.ExitCode() != 7 || out != "" {
		t.Fatal("lost helper exit status")
	}
	writeHelper(install, "kill -TERM $$")
	if state, out, _ := run(bin); state.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM || out != "" {
		t.Fatal("lost helper signal")
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("unexpected settings write")
	}
}
