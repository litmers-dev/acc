package localproxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHandoffTransitionsAndFencing(t *testing.T) {
	for _, reason := range []Reason{Login, TwoFactor, Captcha, Payment} {
		t.Run(string(reason), func(t *testing.T) {
			control, _ := NewControl("one")
			control.Event("agent")
			epoch := control.Snapshot().Epoch
			if _, err := control.Handoff(reason, epoch-1); err == nil {
				t.Fatal("stale handoff accepted")
			}
			status, err := control.Handoff(reason, epoch)
			if err != nil || status.Mode != "paused" || status.Reason != reason {
				t.Fatal(status, err)
			}
			if _, err := control.Handoff(reason, status.Epoch); err == nil {
				t.Fatal("duplicate handoff")
			}
			control.Event("manual")
			if control.Snapshot().Mode != "manual" {
				t.Fatal("not manual")
			}
			status, okay := control.Event("agent")
			if !okay || status.Mode != "agent" || status.Reason != "" {
				t.Fatal("handback did not resume")
			}
			control.Event("stopped")
			if _, okay := control.Event("agent"); okay {
				t.Fatal("late handback revived stopped session")
			}
		})
	}
}

func TestClosedStatusSchema(t *testing.T) {
	control, _ := NewControl("one")
	control.Event("agent")
	if _, err := control.Handoff(Reason("oauth-secret-canary"), control.Snapshot().Epoch); err == nil || strings.Contains(err.Error(), "canary") {
		t.Fatal("unsafe reason")
	}
	if _, okay := control.Event("cookie-secret-canary"); okay {
		t.Fatal("untrusted event")
	}
	data, _ := json.Marshal(control.Snapshot())
	var fields map[string]any
	_ = json.Unmarshal(data, &fields)
	if len(fields) != 4 || strings.Contains(string(data), "canary") {
		t.Fatal("unsafe public status")
	}
	control.Event("failed")
	if _, okay := control.Event("agent"); okay {
		t.Fatal("resumed after failure")
	}
}

func TestControlTerminalHandoffIsBoundedForDisconnectedCaller(t *testing.T) {
	for _, terminal := range []string{"stopped", "failed"} {
		t.Run(terminal, func(t *testing.T) {
			control, err := NewControl("one")
			if err != nil {
				t.Fatal(err)
			}
			before, changed := control.Event(terminal)
			if !changed {
				t.Fatal("terminal event was rejected")
			}

			result := make(chan error, 1)
			go func() {
				_, err := control.Handoff(Reason("invalid"), before.Epoch)
				result <- err
			}()
			select {
			case err := <-result:
				if err == nil || err.Error() != "session control changed; refresh status" {
					t.Fatalf("unexpected terminal handoff error: %v", err)
				}
			case <-time.After(100 * time.Millisecond):
				t.Fatal("terminal handoff waited after caller disconnected")
			}
			if after := control.Snapshot(); after != before {
				t.Fatalf("terminal state changed: before=%+v after=%+v", before, after)
			}
		})
	}
}
