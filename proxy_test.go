package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"acc-cli/localproxy"
)

func TestProxyLinuxFallbackIsNotATunnel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux policy")
	}
	t.Setenv("ACC_TOKEN", "oauth-secret-canary")
	for _, browser := range []string{"chromium", "auto", "ego-lite"} {
		var output, diagnostic bytes.Buffer
		if code := run([]string{"proxy", "start", "--browser", browser, "--session", "one"}, strings.NewReader(""), &output, &diagnostic); code != 0 {
			t.Fatal(diagnostic.String())
		}
		if !strings.Contains(output.String(), `"browser":"chromium"`) || !strings.Contains(output.String(), `"localProxy":false`) || !strings.Contains(diagnostic.String(), "did not start a tunnel") {
			t.Fatal("fallback falsely connected")
		}
		if strings.Contains(output.String()+diagnostic.String(), "secret-canary") {
			t.Fatal("credential leaked")
		}
	}
}

func TestLocalControlRejectsBrowserOriginsAndUnknownData(t *testing.T) {
	control, _ := localproxy.NewControl("one")
	control.Event("agent")
	bridge := &localproxy.Process{Control: control}
	record := proxyRecord{Port: 12345, Key: strings.Repeat("a", 64)}
	stopped := false
	handler := localControlHandler(record, bridge, func() { stopped = true })
	for _, tc := range []struct {
		method, path, host, origin, key, body string
		status                                int
	}{
		{"GET", "/status", "127.0.0.1:12345", "", record.Key, "", 200},
		{"GET", "/status", "localhost:12345", "", record.Key, "", 403},
		{"GET", "/status", "127.0.0.1:12345", "https://attacker.example", record.Key, "", 403},
		{"GET", "/status", "127.0.0.1:12345", "", "wrong", "", 403},
		{"GET", "/status?token=oauth-secret-canary", "127.0.0.1:12345", "", record.Key, "", 403},
		{"POST", "/handoff", "127.0.0.1:12345", "", record.Key, `{"reason":"login","epoch":2,"cookies":"cookie-secret-canary"}`, 400},
		{"POST", "/handoff", "127.0.0.1:12345", "", record.Key, `{"reason":"login","epoch":2} {"token":"secret-canary"}`, 400},
		{"POST", "/detach", "127.0.0.1:12345", "", record.Key, "", 202},
	} {
		r := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tc.key)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: status %d", tc.path, w.Code)
		}
		if strings.Contains(w.Body.String(), "secret-canary") || strings.Contains(w.Body.String(), record.Key) {
			t.Fatal("unsafe response")
		}
	}
	if !stopped {
		t.Fatal("detach not requested")
	}
}

func TestLocalSupervisorRoundTripAndCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux mock executable")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	binary := filepath.Join(t.TempDir(), "ego-browser")
	source := "#!/usr/bin/python3\nimport sys,json\nprint('{\"mode\":\"agent\"}',flush=True)\nfor line in sys.stdin:\n if json.loads(line)['action']=='stop':\n  print('{\"mode\":\"stopped\"}',flush=True)\n  sys.exit(0)\n"
	if err := os.WriteFile(binary, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- serveLocalProxy(localproxy.Selection{Browser: "ego-lite", Local: true, Binary: binary}, "roundtrip", io.Discard, io.Discard)
	}()
	path, _ := proxyPath("roundtrip")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(path)
		if len(data) != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var output bytes.Buffer
	if err := proxyCommand("status", "roundtrip", "", &output); err != nil {
		t.Fatal(err)
	}
	var status localproxy.Status
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.Mode != "agent" {
		t.Fatal("invalid status")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe control record permissions")
	}
	if err := serveLocalProxy(localproxy.Selection{Binary: binary}, "roundtrip", io.Discard, io.Discard); err == nil {
		t.Fatal("duplicate session allowed")
	}
	if err := proxyCommand("detach", "roundtrip", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("detach hung")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("control record survived detach")
	}
}

func TestStatusCannotSmuggleBrowserSecrets(t *testing.T) {
	for _, status := range []localproxy.Status{{Mode: "oauth-secret-canary"}, {Mode: "manual", Reason: "cookie-secret-canary"}} {
		if validProxyStatus(status) {
			t.Fatal("unsafe status accepted")
		}
	}
}
