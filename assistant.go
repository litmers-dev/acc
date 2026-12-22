package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"time"
)

const assistantPath = "/v1/sandboxes"

var assistantID = regexp.MustCompile("^sbx-[a-z0-9]{10}$")
var taskID = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
var assistantUsage = errors.New("usage: acc assistant create idle|always_on [PROJECT SESSION], status ID, stop ID or console")

const assistantStopAttempts = 3

type assistantView struct {
	Recovery string `json:"recovery_capability,omitempty"`
	Project  string `json:"project_id,omitempty"`
	Session  string `json:"session_id,omitempty"`
	ID       string `json:"id"`
	Mode     string `json:"assistantMode"`
	State    string `json:"assistantStatus"`
	Deadline string `json:"deadline"`
}

func (v assistantView) valid() bool {
	return assistantID.MatchString(v.ID) && (v.Mode == "idle" || v.Mode == "always_on") && v.State != ""
}

func (c *standaloneClient) assistant(action, arg string, out io.Writer, scope ...string) error {
	return c.assistantContext(context.Background(), action, arg, out, scope...)
}

func (c *standaloneClient) assistantContext(ctx context.Context, action, arg string, out io.Writer, scope ...string) error {
	if len(scope) != 0 && (action != "create" || len(scope) != 2 || !taskID.MatchString(scope[0]) || !taskID.MatchString(scope[1])) {
		return assistantUsage
	}
	var response bytes.Buffer
	method, path := "GET", assistantPath
	var body []byte
	switch action {
	case "create":
		if arg != "idle" && arg != "always_on" {
			return assistantUsage
		}
		method = "POST"
		input := struct {
			Mode    string `json:"assistantMode"`
			Project string `json:"project_id,omitempty"`
			Session string `json:"session_id,omitempty"`
		}{Mode: arg}
		if len(scope) == 2 {
			input.Project = scope[0]
			input.Session = scope[1]
		}
		body, _ = json.Marshal(input)
	case "status", "stop":
		if !assistantID.MatchString(arg) {
			return assistantUsage
		}
		path += "/" + arg
	default:
		return assistantUsage
	}
	if err := c.assistantRequest(ctx, method, path, body, &response, action == "stop"); err != nil {
		return err
	}
	var v assistantView
	if json.Unmarshal(response.Bytes(), &v) != nil || !v.valid() || (action != "create" && v.ID != arg) {
		return errors.New("expected an assistant session")
	}
	if action == "stop" {
		return c.assistantRequest(ctx, "DELETE", path, nil, io.Discard, true)
	}
	return json.NewEncoder(out).Encode(v)
}

// assistantRequest gives stop a bounded retry budget without making a second
// mutation after cancellation. Reads keep the shared stream behavior, while
// DELETE retries only transient server responses and honors Ctrl-C during the
// backoff and network request.
func (c *standaloneClient) assistantRequest(ctx context.Context, method, path string, body []byte, out io.Writer, retryStop bool) error {
	attempts := 1
	if retryStop && method == "DELETE" {
		attempts = assistantStopAttempts
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
		if err != nil {
			return errors.New("invalid ACC request")
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		if org := os.Getenv("ACC_ORG_ID"); org != "" {
			req.Header.Set("X-ACC-Org", org)
		}
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("ACC request failed. Check the endpoint and network.")
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			_, copyErr := io.CopyBuffer(out, res.Body, make([]byte, 16<<10))
			res.Body.Close()
			if copyErr != nil {
				return errors.New("Incomplete ACC response")
			}
			return nil
		}
		retry := retryStop && method == "DELETE" && (res.StatusCode == 429 || res.StatusCode >= 500)
		res.Body.Close()
		if !retry || attempt+1 == attempts {
			return fmt.Errorf("ACC API returned HTTP %d", res.StatusCode)
		}
		wait := time.Duration(1<<attempt) * 100 * time.Millisecond
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return errors.New("ACC request failed")
}

func runAssistant(args []string, in io.Reader, out io.Writer) error {
	if len(args) < 1 {
		return assistantUsage
	}
	c, rest, err := standaloneClientFromFlags(args[1:], "acc assistant")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if args[0] != "console" {
		if len(rest) < 1 {
			return assistantUsage
		}
		return c.assistantContext(ctx, args[0], rest[0], out, rest[1:]...)
	}
	if len(rest) != 0 {
		return assistantUsage
	}
	scanner := bufio.NewScanner(in)
	for {
		var response bytes.Buffer
		if err := c.assistantRequest(ctx, "GET", assistantPath, nil, &response, false); err != nil {
			return err
		}
		var list struct {
			Sessions []assistantView `json:"sandboxes"`
		}
		if json.Unmarshal(response.Bytes(), &list) != nil {
			return errors.New("invalid sandbox list")
		}
		fmt.Fprintln(out, "OpenClaw sessions · idle sleeps after 15 minutes · always_on listens until the deadline")
		for _, v := range list.Sessions {
			if v.valid() {
				fmt.Fprintf(out, "%s  %q/%q  %s  %q  %q  until %q\n", v.ID, v.Project, v.Session, v.Mode, v.State, v.Recovery, v.Deadline)
			}
		}
		fmt.Fprint(out, "create idle|always_on [PROJECT SESSION] | stop ID | refresh | quit > ")
		if !scanner.Scan() {
			return scanner.Err()
		}
		cmd := strings.Fields(scanner.Text())
		if len(cmd) == 1 && cmd[0] == "quit" {
			return nil
		}
		if len(cmd) == 1 && cmd[0] == "refresh" {
			continue
		}
		if len(cmd) < 2 {
			fmt.Fprintln(out, assistantUsage)
			continue
		}
		if err := c.assistantContext(ctx, cmd[0], cmd[1], out, cmd[2:]...); err != nil {
			fmt.Fprintln(out, err)
		}
	}
}
