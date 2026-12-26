package main

import (
	"bytes"
	"encoding/json"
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

func setup(t *testing.T, api string) {
	t.Helper()
	t.Setenv("ACC_API_URL", api)
	t.Setenv("ACC_TOKEN", "private-test-value")
	t.Setenv("ACC_ORG_ID", "a&b")
	t.Setenv("ACC_PROJECT_ID", "p")
}

func TestRoutes(t *testing.T) {
	setup(t, "https://example.org/base/")
	for _, tc := range []struct{ action, method, path string }{
		{"list", "GET", "services"},
		{"create", "POST", "services"},
		{"get", "GET", "services/s"},
		{"deploy", "POST", "services/s/deploy"},
		{"restart", "POST", "services/s/restart"},
		{"stop", "POST", "services/s/stop"},
		{"rollback", "POST", "services/s/rollback"},
		{"logs", "GET", "services/s/logs"},
		{"exec", "POST", "services/s/exec"},
		{"config", "PATCH", "services/s/config"},
		{"usage", "GET", "services/s/usage"},
		{"operation", "GET", "operations/s"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.Path != "/base/v1/"+tc.path ||
					r.Header.Get("Authorization") != "Bearer private-test-value" {
					t.Error("bad method, path or auth")
				}
				if tc.action != "create" && (r.URL.Query().Get("org_id") != "a&b" || r.URL.Query().Get("project_id") != "p") {
					t.Error("wrong scope")
				}
				if tc.method != "GET" && r.Header.Get("Idempotency-Key") != "k" {
					t.Error("missing idempotency key")
				}
				if tc.action == "create" {
					b, _ := io.ReadAll(r.Body)
					if string(b) != `{"n":9007199254740993,"org_id":"a\u0026b","project_id":"p"}` || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
						t.Error("wrong declaration")
					}
				}
				fmt.Fprint(w, `{"n":9007199254740993}`)
			}))
			defer s.Close()
			args := []string{"--api-url", s.URL + "/base/", "service", tc.action}
			if tc.action == "operation" {
				args = append(args, "get")
			}
			if tc.action == "config" {
				args = append(args, "update")
			}
			if tc.path != "services" {
				args = append(args, "--id", "s")
			}
			if tc.method != "GET" {
				args = append(args, "--idempotency-key", "k", "--json", "-")
			}
			var out, diag bytes.Buffer
			in := strings.NewReader(`{"n":9007199254740993,"org_id":"other","Project_id":"other"}`)
			if code := run(args, in, &out, &diag); code != 0 || out.String() != `{"n":9007199254740993}` || diag.Len() != 0 {
				t.Fatalf("exit %d: %s", code, diag.String())
			}
		})
	}
}

func TestLocalCommands(t *testing.T) {
	setup(t, "")
	for _, arg := range []string{"--help", "--version", "service --help", "service list --help"} {
		var b bytes.Buffer
		if run(strings.Fields(arg), nil, &b, &b) != 0 || b.Len() == 0 || strings.Contains(b.String(), "private-test-value") {
			t.Error(arg)
		}
	}
}

func TestInvalidInput(t *testing.T) {
	setup(t, "https://example.org")
	for _, arg := range []string{
		"", "service nope", "service exec --id s", "service get --id ..", "service get --id a%2fb",
		"service get --id a/b", "service list --api http://example.org", "service list --api https://a@b",
		"service list --api https://example.org?q", "service list --api https://example.org#f",
		"service create --idempotency-key k --json null", "service create --idempotency-key k --json -",
		"service list --token private-test-value --unknown", "service list surprise", "service logs",
	} {
		var b bytes.Buffer
		in := strings.NewReader(`{"x":"` + strings.Repeat("x", maxBody) + `"}`)
		if code := run(strings.Fields(arg), in, &b, &b); code != 2 || strings.Contains(b.String(), "private-test-value") {
			t.Errorf("unexpected exit or output for invalid input: %d", code)
		}
	}
}

func TestSandboxMemoryModeValidation(t *testing.T) {
	for _, body := range []string{
		`{"memory_mode":"agent_compressed"}`,
		`{"profile":"dedicated_uncompressed"}`,
	} {
		if err := validateSandboxMemoryMode([]byte(body)); err != nil {
			t.Fatalf("valid memory mode rejected: %v", err)
		}
	}
	for _, body := range []string{
		`{"memory_mode":"host_default"}`,
		`{"memory_mode":"agent_compressed","profile":"dedicated_uncompressed"}`,
	} {
		if err := validateSandboxMemoryMode([]byte(body)); err == nil {
			t.Fatalf("invalid memory mode accepted: %s", body)
		}
	}
}

func TestFailureAndRedaction(t *testing.T) {
	for _, status := range []int{301, 401, 429, 503, 200} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				t.Error("followed redirect")
			}
			w.Header().Set("Location", "/redirected")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(status)
			if status != 200 {
				fmt.Fprint(w, "private-test-value")
			}
		}))
		setup(t, s.URL)
		var b bytes.Buffer
		if run([]string{"service", "list"}, nil, &b, &b) != 1 || strings.Contains(b.String(), "private-test-value") {
			t.Errorf("did not safely reject %d", status)
		}
		s.Close()
	}
}

func TestStreaming(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "[")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "]")
	}))
	defer s.Close()
	setup(t, s.URL)
	reader, writer := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"service", "logs", "--id", "s"}, nil, writer, io.Discard)
		writer.Close()
	}()
	first := make(chan byte, 1)
	go func() {
		var b [1]byte
		reader.Read(b[:])
		first <- b[0]
	}()
	select {
	case b := <-first:
		if b != '[' {
			t.Error("wrong first byte")
		}
	case <-time.After(3 * time.Second):
		t.Error("no output before EOF")
	}
	close(release)
	rest, err := io.ReadAll(reader)
	if code := <-done; err != nil || string(rest) != "]" || code != 0 {
		t.Error("incomplete stream")
	}
}

func TestStandaloneCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var calls []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer standalone-secret" {
			t.Fatal("missing standalone authorization")
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer s.Close()
	var out, diag bytes.Buffer
	if code := run([]string{"auth", "login", "--api", s.URL, "--token", "standalone-secret"}, nil, &out, &diag); code != 0 {
		t.Fatalf("auth login exit %d: %s", code, diag.String())
	}
	out.Reset()
	if code := run([]string{"auth", "status"}, nil, &out, &diag); code != 0 || strings.Contains(out.String(), "standalone-secret") || !strings.Contains(out.String(), "authenticated=true") {
		t.Fatalf("auth status exit %d: %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"usage"}, nil, &out, &diag); code != 0 || out.String() != `{"ok":true}` {
		t.Fatalf("usage exit %d: %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"sandbox", "create", `{"image":"test"}`}, nil, &out, &diag); code != 0 {
		t.Fatalf("sandbox create exit %d: %s", code, diag.String())
	}
	out.Reset()
	if code := run([]string{"sandbox", "stop", "sb-1"}, nil, &out, &diag); code != 0 {
		t.Fatalf("sandbox stop exit %d: %s", code, diag.String())
	}
	if strings.Join(calls, ",") != "GET /v1/usage,POST /v1/acc/sandboxes,POST /v1/acc/sandboxes/sb-1/stop" {
		t.Fatalf("unexpected standalone calls: %v", calls)
	}
	out.Reset()
	if code := run([]string{"skill", "install", "--dir", filepath.Join(home, "skills")}, nil, &out, &diag); code != 0 {
		t.Fatalf("skill install exit %d: %s", code, diag.String())
	}
	if _, err := os.Stat(filepath.Join(home, "skills", "acc", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewCLI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ACC_TOKEN", "fixture")
	t.Setenv("ACC_ORG_ID", "org")
	t.Setenv("ACC_PROJECT_ID", "project")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]any
		if r.Header.Get("Idempotency-Key") == "" || r.URL.Path != "/v1/acc/previews" || r.Method != "POST" || r.Header.Get("X-ACC-Org") != "org" || json.NewDecoder(r.Body).Decode(&q) != nil || q["project_id"] != "project" || q["worktree"] != "tree" || q["run_id"] != "run" || q["port"] != float64(3000) {
			t.Error("preview request")
		}
	}))
	defer s.Close()
	if err := runPreview([]string{"start", "--api", s.URL, "run", "tree", "vite", "3000"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestDevCLI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ACC_TOKEN", "fixture")
	t.Setenv("ACC_ORG_ID", "org")
	t.Setenv("ACC_PROJECT_ID", "project")
	type request struct {
		Action, Framework string
		Project           string `json:"project_id"`
		Run               string `json:"run_id"`
		Worktree          string
		Port              int
		TTL               int `json:"ttl_seconds"`
	}
	requests := make(chan request, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body request
		if r.Method != "POST" || r.URL.Path != "/v1/acc/previews" || r.Header.Get("Authorization") != "Bearer fixture" ||
			r.Header.Get("X-ACC-Org") != "org" || r.Header.Get("Idempotency-Key") == "" || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("wrong remote preview request")
		}
		select {
		case requests <- body:
		default:
			t.Error("unexpected extra preview request")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	t.Setenv("ACC_API_URL", server.URL)
	for _, args := range [][]string{
		{"dev", "run", "tree", "vite", "3000", "120"},
		{"dev", "status", "run", "tree", "3000"},
		{"dev", "stop", "run", "tree", "3000"},
	} {
		if code := run(args, nil, io.Discard, io.Discard); code != 0 {
			t.Fatalf("dev exited %d for %v", code, args)
		}
	}
	if code := run([]string{"dev", "run", "tree", "bash", "3000"}, nil, io.Discard, io.Discard); code == 0 {
		t.Fatal("unsupported framework accepted")
	}
	if len(requests) != 3 {
		t.Fatalf("got %d requests, want three", len(requests))
	}
	for _, action := range []string{"start", "status", "stop"} {
		got := <-requests
		if got.Action != action || got.Project != "project" || got.Run != "run" || got.Worktree != "tree" || got.Port != 3000 {
			t.Fatalf("wrong request for %s: %+v", action, got)
		}
		if action == "start" && (got.Framework != "vite" || got.TTL != 120) {
			t.Fatal("missing framework or TTL")
		}
	}
}
