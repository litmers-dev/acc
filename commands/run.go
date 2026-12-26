package commands

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

const Help = `acc [--json] login [--api URL] (reads ACC_TOKEN)
acc init --repository OWNER/REPO [--project ID] (creates .acc.json)
acc run|build|script [--repository OWNER/REPO] [--commit SHA] [--idempotency-key KEY] -- COMMAND [ARG...]
  Executes the specified Git revision (default HEAD). Stream status and logs as NDJSON with --json.
acc run --sandbox ID [--project ID] [--timeout 600] -- COMMAND [ARG...]
  Execute argv in an existing remote ACC sandbox and return its result.
acc preset launch --sandbox ID [--idempotency-key KEY] [--interval SECONDS] [--secret-ref REF] NAME
acc preset status --sandbox ID RUN
acc preset retry --sandbox ID --attempt CURRENT RUN
acc preset download --sandbox ID --attempt N RUN FILE
  Use ACC_ORG_ID and an authorized HTTPS --api origin. FILE may be - for raw stdout.
acc sync --sandbox ID FILE... (upload only changed files, 1 MiB each)
acc usage | quote --max-spend-krw N
  run/build/script/quote accept --project ID, --profile S, --timeout 600 and --max-spend-krw N.
  Use --api URL to select an endpoint. Set ACC_ORG_ID and ACC_PROJECT_ID for scope.
acc mcp serve | mcp install [claude|codex|cursor|orca] (prints a command or JSON configuration)
`

type Client struct {
	Base, Token string
	HTTP        *http.Client
}
type Factory func(string, string) (*Client, error)

func Handles(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "login", "init", "run", "build", "script", "sync", "usage", "quote", "mcp", "preset":
		return true
	case "--json":
		// Legacy service calls use --json OBJECT as a payload.
		return len(args) == 1 || !strings.HasPrefix(strings.TrimSpace(args[1]), "{") && args[1] != "-"
	case "--help":
		return len(args) == 2 && args[1] == "--json"
	}
	return false
}

func emit(out io.Writer, machine bool, line string, value any) error {
	if machine {
		return json.NewEncoder(out).Encode(value)
	}
	_, err := fmt.Fprintln(out, line)
	return err
}

func Execute(args []string, in io.Reader, out, diag io.Writer, factory Factory, login func([]string) error) int {
	// Never interpret flags intended for a remote process.
	split := slices.Index(args, "--")
	if split < 0 {
		split = len(args)
	}
	machine := slices.Contains(args[:split], "--json")
	flags := slices.DeleteFunc(slices.Clone(args[:split]), func(v string) bool { return v == "--json" })
	if slices.Contains(flags, "--help") || slices.Contains(flags, "-h") {
		if emit(out, machine, strings.TrimSpace(Help), map[string]string{"help": Help}) != nil {
			return 1
		}
		return 0
	}
	err := execute(append(flags, args[split:]...), in, out, diag, machine, factory, login)
	if err != nil {
		if machine {
			json.NewEncoder(diag).Encode(map[string]string{"error": err.Error()})
		} else {
			fmt.Fprintln(diag, err)
		}
		return 1
	}
	return 0
}

type workspace struct {
	Repository string `json:"repository"`
	Project    string `json:"project_id,omitempty"`
}

var commitPattern = regexp.MustCompile("^[0-9a-f]{40}$")
var repoPattern = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$`)
var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func execute(args []string, in io.Reader, out, diag io.Writer, machine bool, factory Factory, login func([]string) error) error {
	if len(args) == 0 {
		return errors.New("choose a command with acc --help")
	}
	kind, args := args[0], args[1:]
	if !Handles([]string{kind}) || strings.HasPrefix(kind, "-") {
		return errors.New("unknown command. Run acc --help")
	}
	switch kind {
	case "preset":
		return preset(args, out, machine, factory)
	case "mcp":
		return mcp(args, in, out, diag, machine)
	case "login":
		if err := login(args); err != nil {
			return err
		}
		return emit(out, machine, "Authentication saved", map[string]bool{"saved": true})
	}
	fs := flag.NewFlagSet(kind, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var api, token, repository, project, commit, key, sandbox, profile string
	var timeout, capKRW int
	var sandboxRun bool
	remote := kind == "run" || kind == "build" || kind == "script"
	if kind != "init" {
		fs.StringVar(&api, "api", "", "")
	}
	if kind == "usage" {
		fs.StringVar(&token, "token", "", "")
	}
	if remote || kind == "init" {
		fs.StringVar(&repository, "repository", "", "")
	}
	if remote || kind == "init" || kind == "quote" {
		fs.StringVar(&project, "project", os.Getenv("ACC_PROJECT_ID"), "")
	}
	if remote || kind == "quote" {
		fs.StringVar(&profile, "profile", "S", "")
		fs.IntVar(&timeout, "timeout", 600, "")
		fs.IntVar(&capKRW, "max-spend-krw", 0, "")
	}
	if remote {
		fs.StringVar(&key, "idempotency-key", "", "")
		fs.StringVar(&commit, "commit", "", "")
	}
	if kind == "sync" {
		fs.StringVar(&sandbox, "sandbox", "", "")
	}
	if kind == "run" {
		fs.Func("sandbox", "", func(value string) error {
			sandbox, sandboxRun = value, true
			return nil
		})
	}
	if fs.Parse(args) != nil || (!remote && kind != "sync" && fs.NArg() != 0) {
		return errors.New("invalid arguments. See acc --help")
	}
	if kind == "init" {
		return initWorkspace(repository, project, out, machine)
	}
	c, err := factory(api, token)
	if err != nil {
		return err
	}
	switch kind {
	case "usage":
		return c.readJSON("/v1/usage", nil, out, machine)
	case "sync":
		return c.syncFiles(sandbox, fs.Args(), out, machine)
	}
	var w workspace
	if data, e := localFile(".acc.json"); e == nil {
		if json.Unmarshal(data, &w) != nil {
			return errors.New("invalid .acc.json")
		}
	} else if _, statErr := os.Lstat(".acc.json"); !os.IsNotExist(statErr) {
		return errors.New("cannot read .acc.json")
	}
	if project == "" {
		project = w.Project
	}
	if timeout < 1 || int64(timeout) > maxTimeoutSeconds || capKRW < 0 || profile == "" {
		return errors.New("invalid resource limits")
	}
	body := map[string]any{"resource_profile": profile, "timeout_seconds": timeout}
	if project != "" {
		body["project_id"] = project
	}
	if capKRW > 0 {
		body["max_spend_krw"] = capKRW
	}
	if kind == "quote" {
		if capKRW == 0 {
			return errors.New("quote requires positive --max-spend-krw")
		}
		return c.readJSON("/v1/quotes", body, out, machine)
	}
	if delimiter := slices.Index(args, "--"); delimiter < 0 || delimiter+1 != len(args)-fs.NArg() || fs.Arg(0) == "" {
		return errors.New("use -- COMMAND [ARG...]")
	}
	if sandboxRun {
		sandboxFlag := map[string]bool{"api": true, "project": true, "sandbox": true, "timeout": true}
		incompatible := false
		fs.Visit(func(f *flag.Flag) { incompatible = incompatible || !sandboxFlag[f.Name] })
		if incompatible || !idPattern.MatchString(sandbox) || project == "" || timeout > 600 {
			return errors.New("sandbox runs require a valid sandbox ID, project and timeout of 1–600 seconds. Git and resource flags are only for new runs")
		}
		return c.runInSandbox(sandbox, project, fs.Args(), out, machine, timeout)
	}
	if repository == "" {
		repository = w.Repository
	}
	if !repoPattern.MatchString(repository) {
		return errors.New("run acc init --repository OWNER/REPO")
	}
	if commit == "" {
		sha, e := exec.Command("git", "rev-parse", "--verify", "HEAD").Output()
		if e != nil {
			return errors.New("cannot resolve HEAD. Supply --commit SHA")
		}
		commit = strings.TrimSpace(string(sha))
	}
	if !commitPattern.MatchString(commit) || len(key) > 256 {
		return errors.New("invalid commit SHA or idempotency key")
	}
	body["source"] = map[string]string{"type": "git", "repository": repository, "commit_sha": commit}
	body["command"] = fs.Args()
	return c.run(body, project, key, out, machine, timeout)
}

func initWorkspace(repository, project string, out io.Writer, machine bool) error {
	if !repoPattern.MatchString(repository) {
		return errors.New("provide --repository OWNER/REPO")
	}
	f, err := os.OpenFile(".acc.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("cannot create .acc.json. Check permissions or existing file")
	}
	err = json.NewEncoder(f).Encode(workspace{repository, project})
	if closeErr := f.Close(); err != nil || closeErr != nil {
		os.Remove(".acc.json")
		return errors.New("cannot write .acc.json")
	}
	return emit(out, machine, "Created .acc.json", map[string]string{"path": ".acc.json"})
}
