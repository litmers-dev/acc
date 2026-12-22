package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolatedHome(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"XDG_CONFIG_HOME", "ACC_API_BASE", "ACC_API_URL", "ACC_TOKEN", "ACC_ORG_ID", "ACC_PROJECT_ID"} {
		t.Setenv(key, "")
	}
	return home
}

func invoke(t *testing.T, cmd, input string, want int) string {
	t.Helper()
	var buf bytes.Buffer
	got := run(strings.Fields(cmd), strings.NewReader(input), &buf, &buf)
	for _, s := range []string{"fixture-private", "fixture-device", "sensitive-input", "beta", "deferred"} {
		if strings.Contains(strings.ToLower(buf.String()), s) {
			t.Fatal("unsafe CLI output")
		}
	}
	if got != want {
		t.Fatalf("exit %d wanted %d for %s", got, want, strings.Fields(cmd)[0])
	}
	return buf.String()
}

func TestAgentSetup(t *testing.T) {
	for agent, dir := range map[string]string{"claude": ".claude", "codex": ".agents", "gemini": ".gemini"} {
		t.Run(agent, func(t *testing.T) {
			home := isolatedHome(t)
			path := filepath.Join(home, dir, "skills", "acc", "SKILL.md")
			cmd := "skills install --agent " + agent
			for _, prefix := range []string{cmd, "onboarding --agent " + agent} {
				if !strings.Contains(invoke(t, prefix+" --dry-run", "", 0), path) {
					t.Fatal("missing destination")
				}
				invoke(t, prefix, "n\n", 1)
			}
			if files, err := os.ReadDir(home); err != nil || len(files) > 0 {
				t.Fatal("unexpected setup changes")
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/usage" && r.Header.Get("Authorization") != "" {
					t.Error("credential in provider request")
				}
				data, _ := io.ReadAll(r.Body)
				switch r.Method + " " + r.URL.Path {
				case "GET /.well-known/oauth-authorization-server":
					fmt.Fprintf(w, `{"agent_auth":{"device_authorization_endpoint":"http://%[1]s/v1/auth/device/start","verification_uri":"https://console.example/activate","token_endpoint":"http://%[1]s/v1/auth/device/token"}}`, r.Host)
				case "POST /v1/auth/device/start":
					if string(data) != `{"scope":"usage.read"}` {
						t.Error("scope")
					}
					fmt.Fprint(w, `{"device_code":"fixture-device","user_code":"ACD346","verification_uri":"https://console.example/activate","interval":1,"expires_in":30}`)
				case "POST /v1/auth/device/token":
					if string(data) != `{"device_code":"fixture-device"}` {
						t.Error("poll payload")
					}
					fmt.Fprint(w, `{"access_token":"fixture-private","scope":"usage.read","token_type":"Bearer","expires_in":60}`)
				case "GET /v1/usage":
					if r.Header.Get("Authorization") != "Bearer fixture-private" || r.Header.Get("X-ACC-Org") != "org" {
						t.Error("stored login or org missing")
					}
					fmt.Fprint(w, "{}")
				default:
					t.Error("unexpected request")
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			t.Setenv("ACC_API_URL", s.URL)
			output := invoke(t, "onboarding --agent "+agent, "yes\n", 0)
			if !strings.Contains(output, "ACD346") || !strings.Contains(output, "https://console.example/activate") {
				t.Fatal("missing approval instructions")
			}
			config, _ := configPath()
			for _, p := range []string{config, path} {
				if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("file missing or permissions wrong")
				}
			}
			t.Setenv("ACC_API_URL", "")
			t.Setenv("ACC_ORG_ID", "org")
			invoke(t, "usage", "", 0)
			invoke(t, "auth status", "", 0)
			if !strings.Contains(invoke(t, cmd, "y\n", 0), "Already installed") {
				t.Fatal("repeat install")
			}
			if err := os.WriteFile(path, []byte("edited"), 0600); err != nil {
				t.Fatal(err)
			}
			invoke(t, cmd, "y\n", 1)
			invoke(t, "onboarding --agent "+agent, "y\n", 1)
			b, _ := os.ReadFile(path)
			if string(b) != "edited" {
				t.Fatal("overwrote skill")
			}
		})
	}
}

func TestSeparateInstall(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "gemini"} {
		t.Run(agent, func(t *testing.T) {
			home := isolatedHome(t)
			invoke(t, "skills install --agent "+agent, "y\n", 0)
			paths, _ := filepath.Glob(filepath.Join(home, ".*", "skills", "acc", "SKILL.md"))
			if len(paths) != 1 {
				t.Fatal("missing skill")
			}
			data, _ := os.ReadFile(paths[0])
			if !bytes.Contains(data, []byte("name: acc")) || bytes.Contains(data, []byte("--token")) {
				t.Fatal("unsafe template")
			}
		})
	}
}

func TestSetupBoundaries(t *testing.T) {
	home := isolatedHome(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"skills install --agent claude", "skill install --dir " + outside, "skills install", "skills install --agent ../bad", "skills install --agent codex extra", "onboarding --agent invalid", "onboarding --agent codex --token sensitive-input", "auth login --sensitive-input", "auth sensitive-input", "sensitive-input", "sandbox sensitive-input", "usage sensitive-input"} {
		invoke(t, cmd, "yes\n", 1)
	}
	if files, _ := os.ReadDir(outside); len(files) > 0 {
		t.Fatal("wrote outside home")
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent credentials across origins")
	}))
	defer s.Close()
	if err := saveConfig(authConfig{API: "https://api.example", Token: "fixture-private"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACC_API_URL", s.URL)
	t.Setenv("ACC_ORG_ID", "org")
	t.Setenv("ACC_PROJECT_ID", "proj")
	invoke(t, "usage", "", 1)
	invoke(t, "service list", "", 2)
}

func TestProviderFailures(t *testing.T) {
	for _, mode := range []string{"redirect", "invalid", "foreign", "denied", "mismatch", "expired", "excess-scope"} {
		t.Run(mode, func(t *testing.T) {
			home := isolatedHome(t)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/.well-known/oauth-authorization-server":
					if mode == "redirect" {
						http.Redirect(w, r, "/bad", 302)
						return
					}
					if mode == "invalid" {
						fmt.Fprint(w, "fixture-private")
						return
					}
					host := r.Host
					if mode == "foreign" {
						host = "example.invalid"
					}
					fmt.Fprintf(w, `{"agent_auth":{"device_authorization_endpoint":"http://%[1]s/v1/auth/device/start","verification_uri":"https://console.example/activate","token_endpoint":"http://%[1]s/v1/auth/device/token"}}`, host)
				case "/v1/auth/device/start":
					verification := "https://console.example/activate"
					if mode == "mismatch" {
						verification = "https://example.invalid/fixture-private"
					}
					fmt.Fprintf(w, `{"verification_uri":%q,"device_code":"fixture-device","user_code":"ACD346","expires_in":30,"interval":1}`, verification)
				case "/v1/auth/device/token":
					if mode == "excess-scope" {
						fmt.Fprint(w, `{"access_token":"fixture-private","scope":"runs.create","token_type":"Bearer","expires_in":60}`)
						return
					}
					w.WriteHeader(400)
					if mode == "expired" {
						fmt.Fprint(w, `{"error":"expired_token"}`)
						return
					}
					fmt.Fprint(w, `{"error":"access_denied","detail":"fixture-private"}`)
				default:
					t.Error("redirect followed")
				}
			}))
			defer s.Close()
			t.Setenv("ACC_API_URL", s.URL)
			invoke(t, "onboarding --agent codex", "y\n", 1)
			if files, _ := os.ReadDir(home); len(files) > 0 {
				t.Fatal("persisted failed login")
			}
		})
	}
}

func TestPolling(t *testing.T) {
	replies := []string{"authorization_pending", "slow_down", "authorization_pending", "expired_token"}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error":%q}`, replies[0])
		replies = replies[1:]
	}))
	defer s.Close()
	var delays []time.Duration
	_, err := pollGrant(context.Background(), s.Client(), s.URL, grant{Interval: 5}, func(d time.Duration) bool { delays = append(delays, d); return len(delays) <= 4 })
	if err != errExpired || fmt.Sprint(delays) != "[5s 5s 10s 10s]" {
		t.Fatal("polling protocol")
	}
}

func TestOfflineCommands(t *testing.T) {
	isolatedHome(t)
	for _, cmd := range []string{"--help", "-h", "version", "--version", "auth status", "skill install", "onboarding --help", "skills install --help", "sandbox --help", "usage --help", "service --help"} {
		if invoke(t, cmd, "", 0) == "" {
			t.Fatal("empty output")
		}
	}
	for _, cmd := range []string{"version extra", "auth login", "auth status extra", "usage", "sandbox list", "skill install extra", "skills remove"} {
		invoke(t, cmd, "", 1)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-private" {
			t.Error("missing auth")
		}
		if r.URL.Path == "/v1/acc/sandboxes/bad" {
			w.WriteHeader(403)
			fmt.Fprint(w, "fixture-private")
			return
		}
		fmt.Fprint(w, r.Method+" "+r.URL.Path)
	}))
	defer s.Close()
	t.Setenv("ACC_API_URL", s.URL)
	t.Setenv("ACC_TOKEN", "fixture-private")
	invoke(t, "auth login", "", 0)
	t.Setenv("ACC_TOKEN", "")
	t.Setenv("ACC_ORG_ID", "org")
	t.Setenv("ACC_PROJECT_ID", "proj")
	for cmd, want := range map[string]string{
		"usage": "GET /v1/usage", "sandbox list": "GET /v1/acc/sandboxes", "sandbox create": "POST /v1/acc/sandboxes",
		"sandbox get service": "GET /v1/acc/sandboxes/service", "sandbox stop id": "POST /v1/acc/sandboxes/id/stop",
		"service operation --id op": "GET /v1/operations/op", "service config --id id --idempotency-key key --json {}": "PATCH /v1/services/id/config",
	} {
		if invoke(t, cmd, "", 0) != want {
			t.Fatal("wrong route")
		}
	}
	for _, cmd := range []string{"usage extra", "sandbox list extra", "sandbox create []", "sandbox get bad", "sandbox stop ..", "sandbox get a/b", "sandbox unknown", "auth login extra", "sandbox get", "usage --sensitive-input"} {
		invoke(t, cmd, "", 1)
	}
	for _, action := range []string{"list", "create", "get", "deploy", "restart", "stop", "rollback", "logs", "exec", "config", "usage", "operation"} {
		invoke(t, "service "+action+" --invalid", "", 2)
	}
}

func TestConfigSafety(t *testing.T) {
	home := isolatedHome(t)
	t.Setenv("XDG_CONFIG_HOME", "relative")
	invoke(t, "onboarding --agent gemini", "yes\n", 1)
	t.Setenv("XDG_CONFIG_HOME", home)
	p, _ := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("fixture-private"), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, "auth status", "", 1)
	if err := os.Chmod(p, 0644); err != nil {
		t.Fatal(err)
	}
	invoke(t, "onboarding --agent gemini", "yes\n", 1)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "other"), p); err != nil {
		t.Fatal(err)
	}
	invoke(t, "auth status", "", 1)
}

func TestRequiredServiceBodies(t *testing.T) {
	isolatedHome(t)
	setup(t, "https://example.invalid")
	for _, action := range []string{"config", "config update", "exec", "rollback"} {
		invoke(t, "service "+action+" --id s --idempotency-key k", "", 2)
	}
}

func TestLegacyInstallOutput(t *testing.T) {
	home := isolatedHome(t)
	for _, dir := range []string{"", "custom skills"} {
		args := []string{"skill", "install"}
		root := filepath.Join(home, ".agents", "skills")
		if dir != "" {
			root = filepath.Join(home, dir)
			args = append(args, "--dir", root)
		}
		path := filepath.Join(root, "acc", "SKILL.md")
		for i := 0; i < 2; i++ {
			var out, diag bytes.Buffer
			if run(args, nil, &out, &diag) != 0 || out.String() != path+"\n" || diag.Len() != 0 {
				t.Fatal("legacy path contract")
			}
		}
		if err := os.WriteFile(path, []byte("edited"), 0600); err != nil {
			t.Fatal(err)
		}
		if run(args, nil, io.Discard, io.Discard) == 0 {
			t.Fatal("legacy replaced edited skill")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "edited" {
			t.Fatal("legacy edit lost")
		}
	}
}
