package localproxy

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

//go:embed bridge.js
var bridge string

type Process struct {
	mu      sync.Mutex
	input   io.WriteCloser
	cmd     *exec.Cmd
	done    chan struct{}
	Control *Control
	Notify  func(Status)
}

func Start(ctx context.Context, binary, session string, notify func(Status)) (*Process, error) {
	namespace, err := Namespace(session)
	if err != nil {
		return nil, err
	}
	control, _ := NewControl(session)
	cmd := exec.CommandContext(ctx, binary, "--ego-server-name="+namespace, "nodejs", "-e", strings.ReplaceAll(bridge, "__ACC_NAMESPACE__", namespace))
	cmd.Env, cmd.Stderr, cmd.WaitDelay = LocalEnv(), io.Discard, time.Second
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, errors.New("local browser pipe unavailable")
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, errors.New("local browser pipe unavailable")
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		return nil, errors.New("local browser start failed; " + InstallGuidance)
	}
	p := &Process{input: input, cmd: cmd, done: make(chan struct{}), Control: control, Notify: notify}
	ready := make(chan bool, 1)
	go func() {
		defer close(p.done)
		scanner := bufio.NewScanner(output)
		scanner.Buffer(make([]byte, 512), 512)
		for scanner.Scan() {
			// Strict whole-line matching prevents arbitrary browser output from
			// being reflected to logs, users, state files or ACC.
			var event string
			switch scanner.Text() {
			case `{"mode":"agent"}`:
				event = "agent"
			case `{"mode":"manual"}`:
				event = "manual"
			case `{"mode":"stopped"}`:
				event = "stopped"
			case `{"mode":"failed"}`:
				event = "failed"
			default:
				event = "failed"
			}
			if status, changed := control.Event(event); changed && notify != nil {
				notify(status)
			}
			select {
			case ready <- event == "agent":
			default:
			}
			if event == "failed" {
				_ = cmd.Process.Kill()
				break
			}
		}
		if scanner.Err() != nil {
			// A read failure (including an oversized line) does not imply that
			// the bridge exited. Terminate it before Wait, which otherwise can
			// block forever after readiness, and report only our safe state.
			status, changed := control.Event("failed")
			_ = input.Close()
			_ = cmd.Process.Kill()
			if changed && notify != nil {
				notify(status)
			}
		}
		_ = cmd.Wait()
		if control.Snapshot().Mode != "stopped" {
			if status, changed := control.Event("failed"); changed && notify != nil {
				notify(status)
			}
		}
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case okay := <-ready:
		if okay {
			return p, nil
		}
	case <-p.done:
	case <-ctx.Done():
	case <-timer.C:
	}
	_ = cmd.Process.Kill()
	input.Close()
	return nil, errors.New("local browser readiness failed; " + InstallGuidance)
}

func (p *Process) Handoff(reason Reason, epoch uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	status, err := p.Control.Handoff(reason, epoch)
	if err != nil {
		return err
	}
	if p.Notify != nil {
		p.Notify(status)
	}
	if err := json.NewEncoder(p.input).Encode(struct {
		Action string `json:"action"`
	}{"handoff"}); err != nil {
		p.Control.Event("failed")
		return errors.New("local browser unavailable")
	}
	return nil
}

func (p *Process) Done() <-chan struct{} { return p.done }

// Close terminates only this CLI bridge, never the person's browser or other
// sessions. Human-held spaces remain with the user; agent-owned spaces finish.
func (p *Process) Close() error {
	p.mu.Lock()
	_ = json.NewEncoder(p.input).Encode(struct {
		Action string `json:"action"`
	}{"stop"})
	_ = p.input.Close()
	p.mu.Unlock()
	select {
	case <-p.done:
		if p.Control.Snapshot().Mode == "stopped" {
			return nil
		}
	case <-time.After(3 * time.Second):
		_ = p.cmd.Process.Kill()
	}
	p.Control.Event("failed")
	return errors.New("local detach cleanup unconfirmed; inspect Ego Lite on your PC")
}
