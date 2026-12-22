package localproxy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mockBrowser(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable fixture runs on Linux CI")
	}
	path := filepath.Join(t.TempDir(), "ego-browser")
	source := `#!/usr/bin/python3
import sys, json
namespace = sys.argv[1]
if namespace == '--ego-server-name=acc-leak':
    print('oauth-secret-canary', flush=True)
    sys.exit(1)
print('{"mode":"agent"}', flush=True)
for line in sys.stdin:
    action = json.loads(line)['action']
    if action == 'stop':
        print('{"mode":"stopped"}', flush=True)
        sys.exit(0)
    if action == 'handoff':
        print('{"mode":"manual"}', flush=True)
        print('{"mode":"agent"}', flush=True)
`
	if err := os.WriteFile(path, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMockProcessesAreSessionScoped(t *testing.T) {
	binary := mockBrowser(t)
	var processes []*Process
	for _, session := range []string{"one", "two"} {
		p, err := Start(context.Background(), binary, session, nil)
		if err != nil {
			t.Fatal(err)
		}
		processes = append(processes, p)
		defer p.Close()
		if got := p.cmd.Args[1]; got != "--ego-server-name=acc-"+session {
			t.Fatal("unscoped bridge")
		}
		if !strings.Contains(p.cmd.Args[4], `const name = "acc-`+session+`"`) {
			t.Fatal("unscoped task space")
		}
	}
	if err := processes[0].Close(); err != nil {
		t.Fatal(err)
	}
	if processes[1].Control.Snapshot().Mode != "agent" {
		t.Fatal("detach affected another session")
	}
	if err := processes[1].Handoff(Login, processes[1].Control.Snapshot().Epoch); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processes[1].Control.Snapshot().Mode != "agent" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if processes[1].Control.Snapshot().Mode != "agent" {
		t.Fatal("mock handback did not resume")
	}
}

func TestBrowserOutputIsNeverReflected(t *testing.T) {
	var events []Status
	// No callback is needed: the error must also exclude arbitrary output.
	_, err := Start(context.Background(), mockBrowser(t), "leak", nil)
	if err == nil || strings.Contains(fmt.Sprint(err, events), "secret-canary") {
		t.Fatal("unsafe browser output")
	}
}

func TestScannerErrorAfterReadyNotifiesAndReapsLongRunningBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable fixture runs on Linux CI")
	}
	binary := filepath.Join(t.TempDir(), "ego-browser")
	source := `#!/usr/bin/python3
import sys, json, time
print('{"mode":"agent"}', flush=True)
for line in sys.stdin:
    if json.loads(line)['action'] == 'handoff':
        print('x' * 1024, flush=True)
        # Keep stdout and the process alive until the supervisor terminates us.
        # EOF on stdin alone must not make this regression pass.
        while True:
            time.sleep(60)
`
	if err := os.WriteFile(binary, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := make(chan Status, 1)
	p, err := Start(ctx, binary, "scanner-error", func(status Status) {
		if status.Mode == "failed" {
			failed <- status
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Handoff(Login, p.Control.Snapshot().Epoch); err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-failed:
		if status.Session != "scanner-error" || status.Mode != "failed" {
			t.Fatal("invalid failure notification")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scanner error did not notify failure promptly")
	}
	select {
	case <-p.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("scanner error left the bridge running")
	}
	if p.cmd.ProcessState == nil {
		t.Fatal("bridge process was not reaped")
	}
	if _, err := p.input.Write([]byte("unused")); err == nil {
		t.Fatal("bridge stdin remained open")
	}
	if p.Control.Snapshot().Mode != "failed" {
		t.Fatal("scanner error lost the failed state")
	}
}
