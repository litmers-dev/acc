package commands

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var (
	sandboxID        = regexp.MustCompile(`^sbx-[a-z0-9]{10}$`)
	presetRunID      = regexp.MustCompile(`^[a-f0-9]{32}$`)
	presetName       = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	requestKey       = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)
	secretRef        = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,47}$`)
	errPresetUsage   = errors.New("invalid preset arguments. Run acc --help")
	errPresetReceipt = errors.New("missing or inconsistent preset run or attempt")
)

type presetReceipt struct {
	ID                                   string
	ProviderRunID                        string
	Attempt                              int
	Preset, State, ArtifactState, SHA256 string
	Bytes                                *int
}

type presetRequest struct {
	action, target, dest string
	attempt              int
	exec                 func(...string) ([]byte, error)
}

func preset(args []string, out io.Writer, machine bool, factory Factory) error {
	if len(args) == 0 {
		return errPresetUsage
	}
	action := args[0]
	fs := flag.NewFlagSet("preset", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	api := fs.String("api", "", "")
	sandbox := fs.String("sandbox", "", "")
	var attempt, interval int
	var key, ref string
	switch action {
	case "launch":
		fs.StringVar(&key, "idempotency-key", "", "")
		fs.StringVar(&ref, "secret-ref", "", "")
		fs.IntVar(&interval, "interval", 60, "")
	case "retry", "download":
		fs.IntVar(&attempt, "attempt", 0, "")
	case "status":
	default:
		return errPresetUsage
	}
	want := 1
	if action == "download" {
		want = 2
	}
	if fs.Parse(args[1:]) != nil || !sandboxID.MatchString(*sandbox) || fs.NArg() != want {
		return errPresetUsage
	}
	id := fs.Arg(0)
	argv := []string{"get", id}
	if action == "launch" {
		if !presetName.MatchString(id) || interval < 1 || interval > 86400 ||
			key != "" && !requestKey.MatchString(key) || ref != "" && !secretRef.MatchString(ref) {
			return errPresetUsage
		}
		argv = []string{"start", id, "--interval", strconv.Itoa(interval)}
		if key != "" {
			argv = append(argv, "--key", key)
		}
		if ref != "" {
			argv = append(argv, "--secret-ref", ref)
		}
	} else {
		if !presetRunID.MatchString(id) || action != "status" && (attempt < 1 || attempt > 3) {
			return errPresetUsage
		}
		if action == "retry" {
			argv = []string{"retry", id, "--attempt", strconv.Itoa(attempt)}
		}
		if action == "download" && (fs.Arg(1) == "" || machine && fs.Arg(1) == "-") {
			return errPresetUsage
		}
	}
	org := os.Getenv("ACC_ORG_ID")
	if !idPattern.MatchString(org) {
		return errors.New("set ACC_ORG_ID for preset access")
	}
	c, err := factory(*api, "")
	if err != nil {
		return err
	}
	u, err := url.Parse(c.Base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" ||
		strings.ContainsAny(c.Base, "?#") || strings.TrimSpace(c.Token) == "" {
		return errors.New("authenticated HTTPS sandbox origin required")
	}
	req := presetRequest{
		action: action, target: id, dest: fs.Arg(1), attempt: attempt,
		exec: func(command ...string) ([]byte, error) { return c.presetExec(org, *sandbox, command) },
	}
	r, data, err := req.read(argv...)
	if err != nil {
		return err
	}
	if action == "download" {
		return req.download(out, machine, r)
	}
	return emit(out, machine, fmt.Sprintf("%s %s run %s attempt %d (%s)", r.Preset, r.State, r.ID, r.Attempt, r.ProviderRunID), data)
}

func (q presetRequest) read(command ...string) (presetReceipt, json.RawMessage, error) {
	var r presetReceipt
	data, err := q.exec(command...)
	if err != nil {
		return r, nil, err
	}
	if json.Unmarshal(data, &r) != nil || !presetRunID.MatchString(r.ID) || r.Attempt < 1 || r.Attempt > 3 ||
		r.ProviderRunID != r.ID+"-"+strconv.Itoa(r.Attempt) || !idPattern.MatchString(r.State) || !presetName.MatchString(r.Preset) {
		return r, nil, errPresetReceipt
	}
	if q.action == "launch" {
		if r.Preset != q.target {
			return r, nil, errPresetReceipt
		}
	} else if r.ID != q.target || q.action == "retry" && r.Attempt <= q.attempt || q.action == "download" && r.Attempt != q.attempt {
		return r, nil, errPresetReceipt
	}
	return r, data, nil
}

func (q presetRequest) download(out io.Writer, machine bool, r presetReceipt) error {
	if !r.ready() {
		return errors.New("preset artifact unavailable for this attempt")
	}
	blob, err := q.exec("download", r.ID, "-")
	if err != nil {
		return err
	}
	// #4734 downloads the latest attempt. Recheck after reading even when
	// consecutive attempts produce identical bytes.
	after, data, err := q.read("get", r.ID)
	if err != nil {
		return err
	}
	if !after.ready() || after.SHA256 != r.SHA256 || *after.Bytes != len(blob) || *r.Bytes != len(blob) ||
		fmt.Sprintf("%x", sha256.Sum256(blob)) != r.SHA256 {
		return errors.New("preset artifact changed or failed verification")
	}
	dest := q.dest
	if dest == "-" {
		_, err = out.Write(blob)
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("cannot create new artifact file")
	}
	_, err = f.Write(blob)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		os.Remove(dest)
		return errors.New("cannot write artifact")
	}
	return emit(out, machine, fmt.Sprintf("Downloaded run %s attempt %d", r.ID, r.Attempt), data)
}

func (r presetReceipt) ready() bool {
	return (r.State == "succeeded" || r.State == "partial_success") && r.ArtifactState == "stored" &&
		r.Bytes != nil && *r.Bytes >= 0 && *r.Bytes <= 32<<20 && len(r.SHA256) == 64
}
