package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func invoke(t *testing.T, url string, ok bool, args ...string) string {
	t.Helper()
	var out, diag bytes.Buffer
	code := Execute(append([]string{"--json"}, args...), nil, &out, &diag, func(string, string) (*Client, error) {
		return &Client{Base: url, Token: "invalid", HTTP: &http.Client{Timeout: time.Second}}, nil
	}, nil)
	if ok {
		if code != 0 || diag.Len() != 0 || out.Len() == 0 {
			t.Fatalf("%s failed: %s", args[0], diag.String())
		}
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if !json.Valid([]byte(line)) {
				t.Fatal("invalid JSON output")
			}
		}
		return out.String()
	}
	if code == 0 || !json.Valid(diag.Bytes()) || strings.Contains(diag.String(), "private-detail") {
		t.Fatalf("unsafe or missing error for %s", args[0])
	}
	return diag.String()
}

func TestRunRevisionAndStream(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ACC_PROJECT_ID", "")
	invoke(t, "", true, "init", "--repository", "example/source", "--project", "p")
	invoke(t, "", false, "init", "--repository", "example/other")
	sha := strings.Repeat("a", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/runs":
			var input struct {
				Source  map[string]string
				Command []string
				Project string `json:"project_id"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Project != "p" || input.Source["repository"] != "example/source" || input.Source["commit_sha"] != sha || strings.Join(input.Command, "|") != "test|two words|--json|--help" || r.Header.Get("Idempotency-Key") == "" {
				t.Error("wrong create request")
			}
			fmt.Fprint(w, `{"id":"r","status":"queued"}`)
		case "GET /v1/runs/r/events":
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Error("missing SSE accept")
			}
			fmt.Fprint(w, ": connected\n\ndata: {\"log\":\"building\"}\n\ndata: {\"status\":\"succeeded\"}\n\n")
		default:
			t.Error("unexpected route")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	for _, kind := range []string{"run", "build", "script"} {
		result := invoke(t, server.URL, true, kind, "--commit", sha, "--", "test", "two words", "--json", "--help")
		if !strings.Contains(result, "building") || !strings.Contains(result, "succeeded") {
			t.Fatal("incomplete events")
		}
	}
	invoke(t, server.URL, false, "run", "test")
}

func TestLoadingBeforeEOF(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	out, writer := io.Pipe()
	defer out.Close()
	done := make(chan error, 1)
	go func() { defer writer.Close(); done <- events(r, writer, true) }()
	go func() { fmt.Fprint(w, "data: {\"status\":\"running\"}\n\n") }()
	got := make(chan string, 1)
	go func() { b := make([]byte, 100); n, _ := out.Read(b); got <- string(b[:n]) }()
	select {
	case line := <-got:
		if !strings.Contains(line, "running") {
			t.Fatal("no loading state")
		}
	case <-time.After(time.Second):
		t.Fatal("buffered until EOF")
	}
	w.Close()
	if <-done == nil {
		t.Fatal("truncated stream succeeded")
	}
	for _, data := range []string{`{"status":"failed"}`, `{"status":"succeeded","exit_code":2}`, "bad"} {
		if events(strings.NewReader("data: "+data+"\n\n"), io.Discard, false) == nil {
			t.Fatal("failure accepted")
		}
	}
}

func TestRunInExistingSandbox(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ACC_ORG_ID", "org")
	t.Setenv("ACC_PROJECT_ID", "project")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var input struct {
			Command []string `json:"command"`
			Timeout int      `json:"timeout_seconds"`
		}
		if r.Method != "POST" || r.URL.Path != "/v1/sandboxes/env_a/exec" ||
			r.URL.Query().Get("project_id") != "project" || r.Header.Get("X-ACC-Org") != "org" ||
			r.Header.Get("Authorization") != "Bearer invalid" || json.NewDecoder(r.Body).Decode(&input) != nil ||
			strings.Join(input.Command, "|") != "test|two words|--json" || input.Timeout != 60 {
			t.Error("wrong sandbox command request")
		}
		switch calls.Load() {
		case 1:
			fmt.Fprint(w, `{"id":"op_a","environment_id":"env_a","state":"succeeded","exit_code":0,"output":"remote"}`)
		case 2:
			fmt.Fprint(w, `{"id":"op_b","environment_id":"env_a","state":"failed","exit_code":1}`)
		case 3:
			fmt.Fprint(w, `{"id":"op_c","environment_id":"different","state":"succeeded","exit_code":0}`)
		default:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "private-detail")
		}
	}))
	defer server.Close()

	args := []string{"run", "--sandbox", "env_a", "--timeout", "60", "--", "test", "two words", "--json"}
	if got := invoke(t, server.URL, true, args...); !strings.Contains(got, `"output":"remote"`) {
		t.Fatal("missing remote output")
	}
	invoke(t, server.URL, false, args...)
	invoke(t, server.URL, false, args...)
	invoke(t, server.URL, false, args...)
	invoke(t, server.URL, false, "run", "--sandbox", "env_a", "--commit", strings.Repeat("a", 40), "--", "test")
	invoke(t, server.URL, false, "run", "--sandbox=", "--", "test")
	if calls.Load() != 4 {
		t.Fatalf("got %d remote calls, want four without retries or fallback", calls.Load())
	}
}

func TestUsageErrorsAndRetry(t *testing.T) {
	for _, status := range []int{401, 403, 200, 503} {
		var calls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 2 {
				fmt.Fprint(w, `{"items":[]}`)
				return
			}
			w.WriteHeader(status)
			if status != 200 {
				fmt.Fprint(w, "private-detail")
			}
		}))
		result := invoke(t, s.URL, status == 503, "usage")
		s.Close()
		if status == 503 && (calls.Load() != 2 || !strings.Contains(result, "items")) {
			t.Fatal("read retry")
		}
		if status != 503 && calls.Load() != 1 {
			t.Fatal("unexpected retry")
		}
		if status == 401 && !strings.Contains(result, "expired") {
			t.Fatal("missing expired key guidance")
		}
		if status == 403 && !strings.Contains(result, "permissions") {
			t.Fatal("missing permission guidance")
		}
		if status == 200 {
			invoke(t, s.URL, false, "usage")
		}
	}
}

func TestQuoteNoReplay(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		if r.Method != "POST" || r.URL.Path != "/v1/quotes" || json.NewDecoder(r.Body).Decode(&body) != nil || body["max_spend_krw"] != float64(10) {
			t.Error("quote request")
		}
		w.WriteHeader(503)
	}))
	defer s.Close()
	invoke(t, s.URL, false, "quote", "--max-spend-krw", "10")
	if calls.Load() != 1 {
		t.Fatal("replayed quote")
	}
}

func TestSyncDelta(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, file := range []string{"same", "new file", "changed"} {
		if err := os.WriteFile(file, []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("same", "link"); err != nil {
		t.Fatal(err)
	}
	var puts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes/s/files" {
			t.Error("path")
		}
		if r.Method == "GET" {
			switch r.URL.Query().Get("path") {
			case "same":
				fmt.Fprint(w, "abc")
			case "changed":
				fmt.Fprint(w, "old")
			default:
				w.WriteHeader(404)
			}
			return
		}
		var b map[string]string
		if r.Method != "PUT" || json.NewDecoder(r.Body).Decode(&b) != nil || b["content"] != "YWJj" || b["encoding"] != "base64" || b["path"] == "same" {
			t.Error("unexpected upload")
		}
		puts.Add(1)
	}))
	defer s.Close()
	invoke(t, s.URL, true, "sync", "--sandbox", "s", "same", "new file", "changed")
	for _, file := range []string{"../outside", "link", "."} {
		invoke(t, s.URL, false, "sync", "--sandbox", "s", file)
	}
	if puts.Load() != 2 {
		t.Fatal("delta mismatch")
	}
}

func TestResultReadyFetchesTerminalState(t *testing.T) {
	t.Chdir(t.TempDir())
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/runs":
			fmt.Fprint(w, `{"id":"a-1","status":"queued"}`)
		case "GET /v1/runs/a-1/events":
			fmt.Fprint(w, "data: {\"type\":\"result_ready\"}\n\n")
		case "GET /v1/runs/a-1":
			fmt.Fprint(w, `{"status":"failed","exit_code":9}`)
		default:
			t.Error("unexpected route")
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	if !strings.Contains(invoke(t, s.URL, false, "run", "--repository", "test/source", "--commit", strings.Repeat("b", 40), "--", "false"), "remote run failed") {
		t.Fatal("lost final result")
	}
}
