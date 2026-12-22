package commands

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const runID = "0123456789abcdef0123456789abcdef"
const sandbox = "sbx-abcdefghij"
const artifact = "\x00\xffreport\n"

func receipt(n int) string {
	return fmt.Sprintf(`{"id":%q,"preset":"python","state":"succeeded","attempt":%d,"providerRunId":"%s-%d","artifactState":"stored","bytes":%d,"sha256":"%x"}`, runID, n, runID, n, len(artifact), sha256.Sum256([]byte(artifact)))
}

// A loopback TLS peer speaks the sandbox wire protocol. No remote command runs.
type exchange struct {
	argv   []string
	stdout string
}

func peer(t *testing.T, script ...exchange) Factory {
	t.Helper()
	t.Setenv("ACC_ORG_ID", "org-a")
	var calls atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(script) || r.Method != "GET" || r.URL.Path != "/v1/sandboxes/"+sandbox+"/exec" || r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get("X-ACC-Org") != "org-a" || r.Header.Get("Upgrade") != "websocket" || r.Header.Get("Sec-WebSocket-Version") != "13" || strings.Contains(r.RequestURI, "test-only") {
			t.Error("unexpected exec request")
			w.WriteHeader(403)
			return
		}
		var argv []string
		if json.Unmarshal([]byte(r.URL.Query().Get("command")), &argv) != nil || !slices.Equal(argv, append([]string{"acc-preset"}, script[i].argv...)) {
			t.Errorf("unexpected argv %q", argv)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		const eof = `{"type":"eof"}`
		frame := make([]byte, 6+len(eof))
		if _, err := io.ReadFull(rw, frame); err != nil || frame[0] != 129 || int(frame[1]) != 128+len(eof) {
			t.Error("missing masked EOF")
			return
		}
		for j := range len(eof) {
			if frame[6+j]^frame[2+j%4] != eof[j] {
				t.Error("invalid EOF")
				return
			}
		}
		// A stderr frame and a fragmented stdout message, then a clean exit.
		conn.Write([]byte("\x82\x07\x02hidden\x02\x01\x01"))
		data := script[i].stdout
		if len(data) < 126 {
			conn.Write([]byte{128, byte(len(data))})
		} else {
			conn.Write([]byte{128, 126, byte(len(data) >> 8), byte(len(data))})
		}
		io.WriteString(conn, data)
		const exit = `{"type":"exit","exitCode":0}`
		conn.Write(append([]byte{129, byte(len(exit))}, exit...))
	}))
	t.Cleanup(func() {
		s.Close()
		if int(calls.Load()) != len(script) {
			t.Errorf("got %d requests, want %d", calls.Load(), len(script))
		}
	})
	return func(api, token string) (*Client, error) {
		if token != "" {
			t.Fatal("unexpected token override")
		}
		return &Client{Base: s.URL, Token: "test-only", HTTP: s.Client()}, nil
	}
}

func callPreset(t *testing.T, f Factory, ok bool, args ...string) string {
	t.Helper()
	var out, diag bytes.Buffer
	rc := Execute(append([]string{"preset", args[0], "--sandbox", sandbox}, args[1:]...), nil, &out, &diag, f, nil)
	if (rc == 0) != ok || !ok && out.Len() != 0 || strings.Contains(diag.String(), "test-only") || strings.Contains(out.String(), "hidden") {
		t.Fatalf("unexpected exit %d, diagnostic %q", rc, diag.String())
	}
	return out.String()
}

func TestPresetLifecycle(t *testing.T) {
	get := exchange{[]string{"get", runID}, receipt(2)}
	download := exchange{[]string{"download", runID, "-"}, artifact}
	f := peer(t, exchange{[]string{"start", "python", "--interval", "60", "--key", "demo"}, receipt(1)}, exchange{[]string{"get", runID}, receipt(1)}, exchange{[]string{"retry", runID, "--attempt", "1"}, receipt(2)}, get, download, get, get, download, get, get, download, get)
	if !Handles([]string{"preset"}) || !strings.Contains(callPreset(t, f, true, "launch", "--idempotency-key", "demo", "python"), runID) {
		t.Fatal("launch missing run")
	}
	if strings.TrimSpace(callPreset(t, f, true, "status", "--json", runID)) != receipt(1) {
		t.Fatal("missing status metadata")
	}
	if !strings.Contains(callPreset(t, f, true, "retry", "--attempt", "1", runID), runID+"-2") {
		t.Fatal("missing new attempt")
	}
	path := filepath.Join(t.TempDir(), "output")
	callPreset(t, f, true, "download", "--attempt", "2", runID, path)
	if data, err := os.ReadFile(path); err != nil || string(data) != artifact {
		t.Fatal("artifact mismatch")
	}
	callPreset(t, f, false, "download", "--attempt", "2", runID, path)
	if callPreset(t, f, true, "download", "--attempt", "2", runID, "-") != artifact {
		t.Fatal("corrupt stdout")
	}
}

func TestPresetRejectsMismatchedResults(t *testing.T) {
	get := exchange{[]string{"get", runID}, receipt(1)}
	download := exchange{[]string{"download", runID, "-"}, artifact}
	for name, script := range map[string][]exchange{
		"wrong run":      {{get.argv, strings.ReplaceAll(receipt(1), runID, strings.Repeat("b", 32))}},
		"wrong attempt":  {{get.argv, receipt(2)}},
		"wrong provider": {{get.argv, strings.Replace(receipt(1), runID+"-1", runID+"-2", 1)}},
		"expired":        {{get.argv, strings.Replace(receipt(1), "stored", "expired", 1)}},
		"race":           {get, download, {get.argv, receipt(2)}},
		"digest":         {get, {download.argv, strings.Repeat("a", len(artifact))}, get},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "output")
			callPreset(t, peer(t, script...), false, "download", "--attempt", "1", runID, path)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("unverified file created")
			}
		})
	}
}

func TestPresetFailClosed(t *testing.T) {
	f := peer(t)
	callPreset(t, f, false, "launch", "--secret-ref", "../key", "slack")
	callPreset(t, f, false, "retry", runID)
	callPreset(t, f, false, "status", "../run")
	callPreset(t, f, false, "download", "--attempt", "1", "--json", runID, "-")
	t.Setenv("ACC_ORG_ID", "")
	callPreset(t, f, false, "status", runID)
}

func TestPresetBadStream(t *testing.T) {
	for _, wire := range []string{"", "\x82\x01\x03", "\x82\xff", "\x88\x00", "\x82\x7f\x00\x00\x00\x00\x02\x00\x00\x02", "\x81\x0f" + `{"type":"exit"}`, "\x81\x1c" + `{"type":"exit","exitCode":1}`} {
		if data, err := presetStream(bytes.NewBufferString("\x82\x02\x01x" + wire)); err == nil || data != nil {
			t.Fatal("accepted incomplete or failed stream")
		}
	}
}

func TestPresetUnavailable(t *testing.T) {
	t.Setenv("ACC_ORG_ID", "org-a")
	for _, status := range []int{302, 401, 403, 404, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/other")
				http.Error(w, "test-only", status)
			}))
			defer s.Close()
			f := func(string, string) (*Client, error) {
				return &Client{Base: s.URL, Token: "test-only", HTTP: s.Client()}, nil
			}
			callPreset(t, f, false, "launch", "python")
			if calls.Load() != 1 {
				t.Fatal("retried or followed redirect")
			}
		})
	}
}

func TestPresetRetryKeepsRun(t *testing.T) {
	for _, data := range []string{receipt(1), strings.ReplaceAll(receipt(2), runID, strings.Repeat("a", 32))} {
		f := peer(t, exchange{[]string{"retry", runID, "--attempt", "1"}, data})
		callPreset(t, f, false, "retry", "--attempt", "1", runID)
	}
}
