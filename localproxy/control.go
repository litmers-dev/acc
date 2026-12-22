package localproxy

import (
	"errors"
	"sync"
)

type Reason string

const (
	Login     Reason = "login"
	TwoFactor Reason = "2fa"
	Captcha   Reason = "captcha"
	Payment   Reason = "payment"
)

func ValidReason(reason Reason) bool {
	return reason == Login || reason == TwoFactor || reason == Captcha || reason == Payment
}

// Status is the entire public result. It cannot contain a URL, page contents,
// cookies, storage state, credentials, arbitrary SDK errors, or OAuth tokens.
type Status struct {
	Session string `json:"session"`
	Browser string `json:"browser"`
	Mode    string `json:"mode"`
	Epoch   uint64 `json:"epoch"`
	Reason  Reason `json:"reason,omitempty"`
}

// Control mirrors the existing GUI Gate's agent/paused/manual/failed states.
// Epoch fencing prevents late waitForControl completions from reviving a
// detached, failed or superseded session.
type Control struct {
	mu     sync.Mutex
	status Status
}

func NewControl(session string) (*Control, error) {
	if _, err := Namespace(session); err != nil {
		return nil, err
	}
	return &Control{status: Status{Session: session, Browser: "ego-lite", Mode: "paused", Epoch: 1}}, nil
}

func (c *Control) Snapshot() Status { c.mu.Lock(); defer c.mu.Unlock(); return c.status }

func (c *Control) Event(event string) (Status, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.Mode == "stopped" || c.status.Mode == "failed" {
		return c.status, false
	}
	switch event {
	case "agent":
		if c.status.Mode != "paused" && c.status.Mode != "manual" {
			return c.status, false
		}
		c.status.Mode, c.status.Reason = "agent", ""
	case "manual":
		if c.status.Mode != "paused" {
			return c.status, false
		}
		c.status.Mode = "manual"
	case "failed", "stopped":
		c.status.Mode, c.status.Reason = event, ""
	default:
		return c.status, false
	}
	c.status.Epoch++
	return c.status, true
}

func (c *Control) Handoff(reason Reason, epoch uint64) (Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Terminal states win over request validation. A caller that disconnects
	// while the listener is shutting down must not receive a different error
	// based on stale or malformed handoff data, and must never reopen control.
	if c.status.Mode == "stopped" || c.status.Mode == "failed" {
		return c.status, errors.New("session control changed; refresh status")
	}
	if !ValidReason(reason) {
		return c.status, errors.New("handoff reason must be login, 2fa, captcha or payment")
	}
	if c.status.Mode != "agent" || c.status.Epoch != epoch {
		return c.status, errors.New("session control changed; refresh status")
	}
	c.status.Mode, c.status.Reason = "paused", reason
	c.status.Epoch++
	return c.status, nil
}
