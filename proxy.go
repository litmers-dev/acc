package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"acc-cli/localproxy"
)

// This is a local control supervisor, not an ACC network tunnel. No HTTP
// client here may contact an address other than the recorded loopback port.
type proxyRecord struct {
	Port int    `json:"port"`
	Key  string `json:"key"`
}

func proxyHost() localproxy.Host {
	home, _ := os.UserHomeDir()
	return localproxy.Host{OS: runtime.GOOS, Home: home, LookPath: exec.LookPath, Run: localproxy.Run}
}

func proxyPath(session string) (string, error) {
	if _, err := localproxy.Namespace(session); err != nil {
		return "", err
	}
	path, err := configPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "local-proxy", session+".json"), nil
}

func runProxy(args []string, out, diagnostic io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: acc proxy start|status|stop|detach|handoff|browser import")
	}
	action, args := args[0], args[1:]
	if action == "browser" {
		if len(args) == 0 || args[0] != "import" {
			return errors.New("usage: acc proxy browser import --browser chrome|edge|brave")
		}
		action, args = "import", args[1:]
	}
	if action != "start" && action != "status" && action != "stop" && action != "detach" && action != "handoff" && action != "import" {
		return errors.New("invalid local proxy action")
	}
	flags := flag.NewFlagSet("proxy", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	session, browser, reason := "default", "chromium", ""
	if action != "import" {
		flags.StringVar(&session, "session", "default", "")
	}
	if action == "start" || action == "import" {
		flags.StringVar(&browser, "browser", "chromium", "")
	}
	if action == "handoff" {
		flags.StringVar(&reason, "reason", "", "")
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("invalid local proxy options; run acc --help")
	}
	if action == "import" {
		if err := localproxy.Import(context.Background(), browser, proxyHost()); err != nil {
			return err
		}
		fmt.Fprintln(out, "Browser import completed on this PC; no browser data was exported to ACC.")
		return nil
	}
	if _, err := localproxy.Namespace(session); err != nil {
		return err
	}
	if action != "start" {
		return proxyCommand(action, session, localproxy.Reason(reason), out)
	}
	choice, err := localproxy.Select(context.Background(), browser, session, proxyHost())
	if err != nil {
		return err
	}
	if !choice.Local {
		if choice.Guidance != "" {
			fmt.Fprintln(diagnostic, choice.Guidance)
		}
		fmt.Fprintln(diagnostic, "Use the existing ACC Chromium cloud browser with Playwright/CDP and noVNC. This command did not start a tunnel.")
		return json.NewEncoder(out).Encode(choice)
	}
	return serveLocalProxy(choice, session, out, diagnostic)
}

func serveLocalProxy(choice localproxy.Selection, session string, out, diagnostic io.Writer) error {
	path, err := proxyPath(session)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return errors.New("cannot create local proxy control directory")
	}
	// O_EXCL prevents duplicate sessions, symlink replacement and accidental
	// reuse of another bridge's record. Stale records require user inspection.
	recordFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("local session record exists or is unavailable; inspect acc proxy status --session " + session + " before retrying")
	}
	defer os.Remove(path)
	defer recordFile.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("local control listener unavailable")
	}
	defer listener.Close()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return errors.New("local control key unavailable")
	}
	record := proxyRecord{Port: listener.Addr().(*net.TCPAddr).Port, Key: hex.EncodeToString(key)}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var outputMu sync.Mutex
	bridge, err := localproxy.Start(context.Background(), choice.Binary, session, func(status localproxy.Status) {
		outputMu.Lock()
		defer outputMu.Unlock()
		_ = json.NewEncoder(out).Encode(status)
		if status.Mode == "manual" {
			fmt.Fprintln(diagnostic, "\aAction needed on your PC: complete the requested browser step in Ego Lite and return control there. The agent resumes after your handback.")
		}
	})
	if err != nil {
		return err
	}
	defer bridge.Close()
	if err := json.NewEncoder(recordFile).Encode(record); err != nil {
		return errors.New("cannot save local proxy control record")
	}
	if err := recordFile.Close(); err != nil {
		return errors.New("cannot save local proxy control record")
	}
	server := &http.Server{ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 3 * time.Second, MaxHeaderBytes: 4096}
	stop := make(chan struct{}, 1)
	server.Handler = localControlHandler(record, bridge, func() {
		select {
		case stop <- struct{}{}:
		default:
		}
	})
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
	case <-bridge.Done():
	case <-stop:
	case <-served:
	}
	shutdown, done := context.WithTimeout(context.Background(), 4*time.Second)
	defer done()
	_ = server.Shutdown(shutdown)
	return bridge.Close()
}

func localControlHandler(record proxyRecord, bridge *localproxy.Process, stop func()) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// Deny browser-origin requests and DNS rebinding; this is a CLI-only
		// capability on a numeric loopback address with a per-session local key.
		if r.Host != net.JoinHostPort("127.0.0.1", strconv.Itoa(record.Port)) || r.Header.Get("Origin") != "" || r.URL.RawQuery != "" ||
			subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+record.Key)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/status" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(bridge.Control.Snapshot())
			return
		}
		if r.Method == "POST" && (r.URL.Path == "/stop" || r.URL.Path == "/detach") {
			stop()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/handoff" {
			var request struct {
				Reason localproxy.Reason `json:"reason"`
				Epoch  uint64            `json:"epoch"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256))
			decoder.DisallowUnknownFields()
			var extra any
			if decoder.Decode(&request) != nil || decoder.Decode(&extra) != io.EOF {
				http.Error(w, "invalid control request", 400)
				return
			}
			if err := bridge.Handoff(request.Reason, request.Epoch); err != nil {
				http.Error(w, "control changed; refresh status", 409)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	})
}

func proxyCommand(action, session string, reason localproxy.Reason, out io.Writer) error {
	if action == "handoff" && !localproxy.ValidReason(reason) {
		return errors.New("handoff reason must be login, 2fa, captcha or payment")
	}
	path, err := proxyPath(session)
	if err != nil {
		return err
	}
	// The local record contains only a port and a local control capability.
	file, err := os.Open(path)
	if err != nil {
		return errors.New("no local proxy session; start it on your personal PC")
	}
	defer file.Close()
	var record proxyRecord
	decoder := json.NewDecoder(io.LimitReader(file, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&record) != nil || record.Port < 1 || record.Port > 65535 || len(record.Key) != 64 {
		return errors.New("invalid local control record")
	}
	if _, err := hex.DecodeString(record.Key); err != nil {
		return errors.New("invalid local control record")
	}
	client := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	request := func(method, action, body string) (*http.Response, error) {
		r, _ := http.NewRequest(method, "http://127.0.0.1:"+strconv.Itoa(record.Port)+"/"+action, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+record.Key)
		return client.Do(r)
	}
	response, err := request("GET", "status", "")
	if err != nil {
		return errors.New("local proxy unavailable; inspect the foreground process before removing its stale control record")
	}
	defer response.Body.Close()
	var status localproxy.Status
	if response.StatusCode != 200 || json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&status) != nil || status.Session != session || status.Browser != "ego-lite" || !validProxyStatus(status) {
		return errors.New("invalid local proxy status")
	}
	if action == "status" {
		return json.NewEncoder(out).Encode(status)
	}
	body := ""
	if action == "handoff" {
		data, _ := json.Marshal(struct {
			Reason localproxy.Reason `json:"reason"`
			Epoch  uint64            `json:"epoch"`
		}{reason, status.Epoch})
		body = string(data)
	}
	response, err = request("POST", action, body)
	if err != nil {
		return errors.New("local control request unconfirmed; check status before retrying")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		return errors.New("local control request rejected; refresh status")
	}
	fmt.Fprintln(out, "Local control request accepted. Run acc proxy status --session "+session+" to confirm.")
	return nil
}

func validProxyStatus(status localproxy.Status) bool {
	if status.Reason != "" && !localproxy.ValidReason(status.Reason) {
		return false
	}
	switch status.Mode {
	case "agent", "paused", "manual", "stopped", "failed":
		return true
	default:
		return false
	}
}
