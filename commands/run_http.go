package commands

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func (c *Client) request(method, path string, body any, key, accept string) (*http.Response, error) {
	var data []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, errors.New("invalid request")
		}
		data = b
	}
	client := *c.HTTP

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(method, c.Base+path, bytes.NewReader(data))
		if err != nil {
			return nil, errors.New("invalid endpoint")
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Accept", accept)
		if org := os.Getenv("ACC_ORG_ID"); org != "" {
			req.Header.Set("X-ACC-Org", org)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		res, err := client.Do(req)
		if method == "GET" && attempt == 0 && (err != nil || res.StatusCode == 502 || res.StatusCode == 503 || res.StatusCode == 504) {
			if res != nil {
				res.Body.Close()
			}
			time.Sleep(150 * time.Millisecond)
			continue
		}
		if err != nil {
			return nil, errors.New("ACC unavailable. Check network and endpoint before retrying")
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			return res, nil
		}
		res.Body.Close()
		switch res.StatusCode {
		case 401:
			return nil, errors.New("HTTP 401: missing or expired login. Run acc login")
		case 403:
			return nil, errors.New("HTTP 403: check organization, project and key permissions")
		case 404:
			return nil, errNotFound
		}
		return nil, fmt.Errorf("ACC API returned HTTP %d", res.StatusCode)
	}
}

var errNotFound = errors.New("HTTP 404: resource or route unavailable")

func (c *Client) readJSON(path string, body any, out io.Writer, machine bool) error {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	res, err := c.request(method, path, body, "", "application/json")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if !machine && method == "GET" {
		n, err := io.CopyBuffer(out, res.Body, make([]byte, 16<<10))
		if err != nil || n == 0 {
			return errors.New("empty or incomplete ACC response")
		}
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(b) > 1<<20 || !json.Valid(b) {
		return errors.New("empty, invalid or oversized ACC response")
	}
	_, err = out.Write(b)
	return err
}

type event struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Status  string `json:"status"`
	Log     string `json:"log"`
	Message string `json:"message"`
	Exit    *int   `json:"exit_code"`
}

func report(data []byte, out io.Writer, machine bool) (event, bool, error) {
	var e event
	if json.Unmarshal(data, &e) != nil || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return e, false, errors.New("invalid run event")
	}
	line := strings.TrimSpace(e.ID + " " + e.Status)
	if e.Log != "" {
		line = e.Log
	} else if e.Message != "" {
		line = e.Message
	}
	if err := emit(out, machine, line, json.RawMessage(data)); err != nil {
		return e, false, err
	}
	switch e.Status {
	case "succeeded":
		if e.Exit != nil && *e.Exit != 0 {
			return e, true, errors.New("remote process exited unsuccessfully")
		}
		return e, true, nil
	case "failed", "cancelled", "timed_out":
		return e, true, errors.New("remote run " + e.Status)
	}
	return e, false, nil
}

const maxTimeoutSeconds = int64((1<<63-1)/time.Second) - 60

func (c *Client) runInSandbox(sandbox, project string, argv []string, out io.Writer, machine bool, timeout int) error {
	client := *c
	httpClient := *c.HTTP
	httpClient.Timeout = time.Duration(timeout)*time.Second + time.Minute
	client.HTTP = &httpClient
	path := "/v1/sandboxes/" + sandbox + "/exec?" + url.Values{"project_id": {project}}.Encode()
	payload := struct {
		Command []string `json:"command"`
		Timeout int      `json:"timeout_seconds"`
	}{argv, timeout}
	res, err := client.request("POST", path, payload, "", "application/json")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	const maxReceipt = 8 << 20 // A 1 MiB output can grow up to sixfold when JSON-escaped.
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxReceipt+1))
	var result struct {
		Environment string `json:"environment_id"`
		ID          string `json:"id"`
		State       string `json:"state"`
		Output      string `json:"output"`
		Exit        *int   `json:"exit_code"`
		Truncated   bool   `json:"truncated"`
	}
	if err != nil || len(raw) > maxReceipt || json.Unmarshal(raw, &result) != nil ||
		result.Environment != sandbox || !idPattern.MatchString(result.ID) {
		return errors.New("invalid sandbox run receipt")
	}
	if machine {
		if err := json.NewEncoder(out).Encode(json.RawMessage(raw)); err != nil {
			return err
		}
	} else {
		if _, err := io.WriteString(out, result.Output); err != nil {
			return err
		}
		if result.Truncated {
			if _, err := fmt.Fprintln(out, "\nACC sandbox output truncated"); err != nil {
				return err
			}
		}
	}
	if result.State != "succeeded" || result.Exit == nil || *result.Exit != 0 {
		return errors.New("remote sandbox command did not succeed")
	}
	return nil
}

func (c *Client) run(body map[string]any, project, key string, out io.Writer, machine bool, timeout int) error {
	if key == "" {
		key = rand.Text()
	}
	res, err := c.request("POST", "/v1/runs", body, key, "application/json")
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	res.Body.Close()
	if err != nil || len(data) > 1<<20 {
		return errors.New("incomplete run response")
	}
	e, done, err := report(data, out, machine)
	if err != nil || done {
		return err
	}
	if !idPattern.MatchString(e.ID) {
		return errors.New("missing or invalid run ID")
	}
	// The ordinary 30 second HTTP deadline is too short for builds.
	streamClient := *c
	httpClient := *c.HTTP
	httpClient.Timeout = time.Duration(timeout)*time.Second + time.Minute
	streamClient.HTTP = &httpClient
	path := "/v1/runs/" + e.ID
	var scope string
	if project != "" {
		scope = "?" + url.Values{"project_id": {project}}.Encode()
	}
	stream, err := streamClient.request("GET", path+"/events"+scope, nil, "", "text/event-stream")
	if err != nil {
		return err
	}
	err = events(stream.Body, out, machine)
	stream.Body.Close()
	if !errors.Is(err, errResultReady) {
		return err
	}
	var result bytes.Buffer
	if err := c.readJSON(path+scope, nil, &result, true); err != nil {
		return err
	}
	_, done, err = report(result.Bytes(), out, machine)
	if err != nil {
		return err
	}
	if !done {
		return errors.New("run result has no terminal status")
	}
	return nil
}

var errResultReady = errors.New("fetch final run result")

func events(r io.Reader, out io.Writer, machine bool) error {
	scan := bufio.NewScanner(r)
	scan.Buffer(nil, 1<<20)
	var data bytes.Buffer
	for scan.Scan() {
		line := scan.Text()
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len()+len(v) > 1<<20 {
				return errors.New("oversized run event")
			}
			data.WriteString(strings.TrimPrefix(v, " "))
			data.WriteByte('\n')
		}
		if line == "" && data.Len() > 0 {
			event, done, err := report(data.Bytes(), out, machine)
			if done || err != nil {
				return err
			}
			if event.Type == "result_ready" {
				return errResultReady
			}
			data.Reset()
		}
	}
	return errors.New("run stream ended before a terminal status. Check the run before retrying")
}
