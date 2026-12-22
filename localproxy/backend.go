// Package localproxy owns only the personal PC control boundary. It never
// connects to ACC, exports browser state, or installs software.
package localproxy

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Selection struct {
	Browser  string `json:"browser"`
	Local    bool   `json:"localProxy"`
	Guidance string `json:"guidance,omitempty"`
	Binary   string `json:"-"`
}

// Host is injectable so Linux CI can exercise discovery without installing Ego.
type Host struct {
	OS, Home string
	LookPath func(string) (string, error)
	Run      func(context.Context, string, ...string) ([]byte, error)
}

const InstallGuidance = "Install or update Ego Lite on your personal PC and enable its ego-browser CLI. macOS: ~/.local/bin/ego-browser; Windows: ego-browser.exe on PATH. Start an Ego Lite instance with --ego-server-name=acc-<session-id> matching --session, then retry. Chromium cloud browser remains available; no local tunnel was started."

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
var versionPattern = regexp.MustCompile(`(?:^|[^0-9])([0-9]+)\.([0-9]+)\.([0-9]+)(?:\.[0-9]+)?(?:\s|$)`)

func Namespace(session string) (string, error) {
	if !identifier.MatchString(session) {
		return "", errors.New("session must be 1-64 letters, numbers, underscores or hyphens, starting with a letter or number")
	}
	return "acc-" + session, nil
}

// LocalEnv excludes ACC, OAuth and provider credentials. Browser profiles stay
// under the user's existing OS home; no environment is sent to a server.
func LocalEnv() []string {
	var result []string
	for _, key := range []string{"PATH", "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "SystemRoot", "SYSTEMROOT", "TEMP", "TMP", "TMPDIR", "LANG", "DISPLAY", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			result = append(result, key+"="+value)
		}
	}
	return result
}

type cappedOutput struct{ data []byte }

func (b *cappedOutput) Write(p []byte) (int, error) {
	if len(p) > 4096-len(b.data) {
		return 0, errors.New("browser output limit")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func Run(ctx context.Context, binary string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = LocalEnv()
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	var output cappedOutput
	cmd.Stdout = &output
	err := cmd.Run()
	return output.data, err
}

func supportedVersion(data []byte) bool {
	parts := versionPattern.FindSubmatch(data)
	if len(parts) != 4 {
		return false
	}
	major, _ := strconv.Atoi(string(parts[1]))
	minor, _ := strconv.Atoi(string(parts[2]))
	patch, _ := strconv.Atoi(string(parts[3]))
	return major > 0 || minor > 6 || minor == 6 && patch >= 3
}

func Select(ctx context.Context, requested, session string, host Host) (Selection, error) {
	namespace, err := Namespace(session)
	if err != nil {
		return Selection{}, err
	}
	if requested != "ego-lite" && requested != "chromium" && requested != "auto" {
		return Selection{}, errors.New("browser must be chromium, ego-lite or auto")
	}
	choice := Selection{Browser: "chromium"}
	if requested == "chromium" {
		return choice, nil
	}
	if host.OS != "darwin" && host.OS != "windows" {
		choice.Guidance = "Linux uses Chromium with Playwright/CDP and noVNC. Ego Lite is personal-PC only and is never installed on Linux."
		return choice, nil
	}
	choice.Guidance = InstallGuidance
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	binary, okay := discover(probe, host)
	if !okay {
		return choice, nil
	}
	// A version string is insufficient: verify the named server and SDK. Do not
	// echo any output from a browser process, even on health failure.
	output, err := host.Run(probe, binary, "--ego-server-name="+namespace, "nodejs", "-e", `try { if (typeof taskSpace !== "function") throw Error(); await listTaskSpaces(); console.log("ACC_EGO_HEALTH_OK"); } catch { process.exitCode = 1; }`)
	if err != nil || strings.TrimSpace(string(output)) != "ACC_EGO_HEALTH_OK" {
		return choice, nil
	}
	return Selection{Browser: "ego-lite", Local: true, Binary: binary}, nil
}

func discover(ctx context.Context, host Host) (string, bool) {
	var binary string
	if host.OS == "darwin" {
		binary = filepath.Join(host.Home, ".local", "bin", "ego-browser")
	} else {
		var err error
		binary, err = host.LookPath("ego-browser.exe")
		if err != nil {
			return "", false
		}
	}
	output, err := host.Run(ctx, binary, "--version")
	return binary, err == nil && supportedVersion(output)
}

func Import(ctx context.Context, browser string, host Host) error {
	if browser != "chrome" && browser != "edge" && browser != "brave" {
		return errors.New("import browser must be chrome, edge or brave")
	}
	// Explicit invocation is the opt-in. Never run discovery/import on Linux.
	if host.OS != "darwin" && host.OS != "windows" {
		return errors.New("browser import is personal-PC only; Linux uses Chromium and does not install Ego Lite")
	}
	probe, endProbe := context.WithTimeout(ctx, 5*time.Second)
	binary, okay := discover(probe, host)
	endProbe()
	if !okay {
		return errors.New(InstallGuidance)
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// Import belongs to the vendor's local UI, not an ACC TaskSpace. In
	// particular it must not require a fictitious acc-import server instance.
	_, err := host.Run(bounded, binary, "browser", "import", "--browser", browser)
	if err != nil {
		return errors.New("local browser import failed; check Ego Lite on your PC (no browser output or credentials were exported)")
	}
	return nil
}
