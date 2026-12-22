package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

var snippets = map[string]string{
	"claude": "claude mcp add --transport stdio acc -- acc mcp serve",
	"codex":  "codex mcp add acc -- acc mcp serve",
	"cursor": `{"mcpServers":{"acc":{"command":"acc","args":["mcp","serve"]}}}`,
	"orca":   `{"mcpServers":{"acc":{"command":"acc","args":["mcp","serve"]}}}`,
}

func mcpExecutable() (string, error) {
	// Prefer the matching installation, even if PATH has another version.
	exe, err := os.Executable()
	var path string
	if err == nil && filepath.IsAbs(exe) {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			path, _ = exec.LookPath(filepath.Join(filepath.Dir(real), "acc-mcp"))
		}
	}
	if path == "" {
		// Reject relative PATH matches even when execerrdot is disabled.
		path, err = exec.LookPath("acc-mcp")
		if err != nil || !filepath.IsAbs(path) {
			return "", errors.New("install the matching acc-mcp executable beside acc or on PATH")
		}
	}
	// An alias to acc would execute this same command indefinitely.
	self, _ := os.Stat(exe)
	helper, _ := os.Stat(path)
	if os.SameFile(self, helper) {
		return "", errors.New("acc-mcp points to acc. Install the separate acc-mcp executable")
	}
	return path, nil
}

func mcp(args []string, in io.Reader, out, diag io.Writer, machine bool) error {
	if len(args) == 1 && args[0] == "serve" {
		if machine {
			return errors.New("serve uses MCP stdio, omit --json")
		}
		path, err := mcpExecutable()
		if err != nil {
			return err
		}
		cmd := exec.Command(path, "mcp", "serve")
		// On release platforms keep the client's PID, signals and exit status.
		// Callers supplying their own streams need the subprocess adapter.
		if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && in == os.Stdin && out == os.Stdout && diag == os.Stderr {
			syscall.Exec(cmd.Path, cmd.Args, os.Environ())
			return errors.New("cannot start acc-mcp. Check the executable and its permissions")
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, diag
		if err := cmd.Run(); err != nil {
			return errors.New("acc-mcp failed to start or exited unsuccessfully")
		}
		return nil
	}
	if len(args) == 1 && args[0] == "install" {
		if machine {
			return emit(out, true, "", snippets)
		}
		for _, name := range []string{"claude", "codex", "cursor", "orca"} {
			if _, err := fmt.Fprintln(out, name, snippets[name]); err != nil {
				return err
			}
		}
		return nil
	}
	if len(args) == 2 && args[0] == "install" {
		name := args[1]
		if name == "claude-code" {
			name = "claude"
		}
		if line, ok := snippets[name]; ok {
			return emit(out, machine, line, map[string]string{"client": name, "snippet": line})
		}
	}
	return errors.New("use acc mcp serve or acc mcp install claude|codex|cursor|orca")
}
