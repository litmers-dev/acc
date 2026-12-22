package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAssistantConsole(t *testing.T) {
	const id = "sbx-1234567890"
	const view = `{"id":"sbx-1234567890","assistantMode":"always_on","assistantStatus":"listening","labels":{"repo":"excluded"}}`
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("missing auth")
		}
		calls = append(calls, r.Method)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sandboxes":
			b, _ := io.ReadAll(r.Body)
			if string(b) != `{"assistantMode":"always_on","project_id":"p1","session_id":"s1"}` {
				t.Error("wrong input")
			}
			io.WriteString(w, view)
		case "GET /v1/sandboxes":
			io.WriteString(w, `{"sandboxes":[`+view+`]}`)
		case "GET /v1/sandboxes/" + id:
			io.WriteString(w, view)
		case "DELETE /v1/sandboxes/" + id:
			w.WriteHeader(204)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	setup(t, server.URL)
	t.Setenv("ACC_API_BASE", server.URL)
	var out bytes.Buffer
	if err := runStandalone([]string{"assistant", "console"}, strings.NewReader("create always_on p1 s1\nstop "+id+"\nquit\n"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := runStandalone([]string{"assistant", "status", id}, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"create", "other"}, {"create", "idle", "../x", "s1"}, {"create", "idle", "p1"}, {"stop", "../other"}} {
		if runAssistant(args, nil, &out) == nil {
			t.Error("invalid command accepted")
		}
	}
	if !strings.Contains(out.String(), "listening") || strings.Contains(out.String(), "excluded") || strings.Join(calls, " ") != "GET POST GET GET DELETE GET GET" {
		t.Error("wrong console actions or unsafe output")
	}
}
