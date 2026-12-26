// Command acc streams scoped service API responses to stdout.
package main

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"acc-cli/commands"
)

// Set these with -ldflags at release time. Never guess a bearer token destination.
var version = "dev"
var defaultAPI string

// The skill is bundled so installation works without a network request.
//
//go:embed skill/SKILL.md
var bundledSkill embed.FS

type authConfig struct {
	Token string `json:"token"`
	API   string `json:"api"`
}

const usage = commands.Help + `acc version | --version | --help
acc onboarding --agent claude|codex|gemini [--dry-run]
  Approve read-only usage access in your browser, save login and install the skill.
acc skills install --agent all|orca|claude|codex|cursor|opencode|gemini [--dry-run]
  Confirm the destination interactively. Dry run makes no requests or changes.
acc skill install --agent all|orca|claude|codex|cursor|opencode|gemini [--dry-run]
acc upgrade
acc auth login [--api URL] (use ACC_TOKEN from a secret manager) | auth status
acc preview start RUN TREE next|vite|fastapi PORT [TTL_SECONDS]
acc preview status|stop RUN TREE PORT | preview operation ID
acc dev RUN TREE next|vite|fastapi PORT [TTL_SECONDS]
acc dev status|stop RUN TREE PORT | dev operation ID
  Start or manage a remote dev preview in an existing ACC run.
acc proxy start --browser chromium|ego-lite|auto [--session ID]
acc proxy status|stop|detach [--session ID]
acc proxy handoff --reason login|2fa|captcha|payment [--session ID]
acc proxy browser import --browser chrome|edge|brave
acc usage | sandbox list | sandbox create [OBJECT] | sandbox get ID | sandbox stop ID
acc offload --repo OWNER/REPO --run-id ID [--tool TOOL] [--sha SHA] [--reuse] [--plan-only | --plan-id ID] [--wait] build|test
  For approved BYOC use --region seoul --residency kr-only --quote-id ID --budget-micros N
acc assistant create idle|always_on [PROJECT SESSION] | assistant status ID | assistant stop ID | assistant console
acc [flags] service ACTION [flags]
  list | create | get | deploy | restart | stop | rollback | logs | exec | config | usage | operation
  --api-url URL  --org ID  --project ID  --id ID  --idempotency-key KEY  --json OBJECT|-
  Set ACC_TOKEN, ACC_API_URL, ACC_ORG_ID and ACC_PROJECT_ID for unattended use.
  Use --version to print the release. Responses stream to stdout.
`

type options struct {
	api, token, org, project, id, key, body string
}

func main() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(16 << 20)
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, in io.Reader, out, diagnostic io.Writer) int {
	if commands.Handles(args) {
		return commands.Execute(args, in, out, diagnostic, func(api, token string) (*commands.Client, error) {
			var flags []string
			if api != "" {
				flags = []string{"--api", api}
			}
			if token != "" {
				flags = append(flags, "--token", token)
			}
			c, _, err := standaloneClientFromFlags(flags, "acc")
			if err != nil {
				return nil, err
			}
			return &commands.Client{Base: c.base, Token: c.token, HTTP: c.http}, nil
		}, func(flags []string) error {
			return runAuth(append([]string{"login"}, flags...), io.Discard, diagnostic)
		})
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(out, "acc", version)
		return 0
	}
	if len(args) > 0 && args[0] != "service" && !strings.HasPrefix(args[0], "-") {
		if err := runStandalone(args, in, out, diagnostic); err != nil {
			fmt.Fprintln(diagnostic, err)
			return 1
		}
		return 0
	}
	var o options
	fs := flag.NewFlagSet("acc", flag.ContinueOnError)
	// The default flag printer can expose environment values and invalid input.
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.api, "api-url", os.Getenv("ACC_API_URL"), "")
	fs.StringVar(&o.api, "api", o.api, "")
	fs.StringVar(&o.token, "token", os.Getenv("ACC_TOKEN"), "")
	fs.StringVar(&o.org, "org", os.Getenv("ACC_ORG_ID"), "")
	fs.StringVar(&o.project, "project", os.Getenv("ACC_PROJECT_ID"), "")
	fs.StringVar(&o.key, "idempotency-key", "", "")
	fs.StringVar(&o.body, "json", "", "")
	fs.StringVar(&o.id, "id", "", "")
	err := fs.Parse(args)
	args = fs.Args()
	var action string
	if err == nil && len(args) >= 2 && args[0] == "service" {
		action, args = args[1], args[2:]
		if len(args) > 0 && (action == "config" && args[0] == "update" || action == "operation" && args[0] == "get") {
			args = args[1:]
		}
		err = fs.Parse(args)
	}
	if err == flag.ErrHelp || action == "--help" || action == "-h" {
		fmt.Fprint(out, usage)
		return 0
	}
	if err != nil || action == "" || fs.NArg() != 0 {
		fmt.Fprint(diagnostic, usage)
		return 2
	}
	if o.token == "" {
		c, err := loadConfig()
		if err != nil {
			fmt.Fprintln(diagnostic, "Cannot read ACC login")
			return 1
		}
		o.api = firstNonEmpty(o.api, os.Getenv("ACC_API_BASE"), c.API)
		if sameAPI(o.api, c.API) {
			o.token = c.Token
		}
	}
	req, err := o.request(action, in)
	if err != nil {
		fmt.Fprintln(diagnostic, err)
		return 2
	}
	client := http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(diagnostic, "ACC request failed. Check the endpoint and network.")
		return 1
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		fmt.Fprintf(diagnostic, "ACC API returned HTTP %d\n", res.StatusCode)
		return 1
	}
	if _, err := io.CopyBuffer(struct{ io.Writer }{out}, res.Body, make([]byte, 16<<10)); err != nil {
		fmt.Fprintln(diagnostic, "Incomplete ACC response")
		return 1
	}
	return 0
}

type standaloneClient struct {
	base, token string
	http        *http.Client
}

func runStandalone(args []string, in io.Reader, out, diagnostic io.Writer) error {
	if last := args[len(args)-1]; last == "--help" || last == "-h" {
		fmt.Fprint(out, usage)
		return nil
	}
	switch args[0] {
	case "proxy":
		return dispatchProxy(args[1:], out, diagnostic)
	case "onboarding", "skills":
		return setupAgent(args, in, out, diagnostic)
	case "version":
		if len(args) != 1 {
			return errors.New("usage: acc version")
		}
		_, err := fmt.Fprintln(out, version)
		return err
	case "upgrade":
		if len(args) != 1 {
			return errors.New("usage: acc upgrade")
		}
		return runUpgrade(out, diagnostic)
	case "auth":
		return runAuth(args[1:], out, diagnostic)
	case "usage":
		return runStandaloneAPI(args[1:], "GET", "/v1/usage", nil, out)
	case "preview":
		return runPreview(args[1:], out)
	case "dev":
		devArgs := args[1:]
		if len(devArgs) == 0 || (devArgs[0] != "status" && devArgs[0] != "stop" && devArgs[0] != "operation" && devArgs[0] != "start") {
			devArgs = append([]string{"start"}, devArgs...)
		}
		return runPreview(devArgs, out)
	case "offload":
		return runOffload(args[1:], out)
	case "sandbox":
		return runSandbox(args[1:], out)
	case "session":
		return runSession(args[1:], out)
	case "assistant":
		return runAssistant(args[1:], in, out)
	case "skill":
		return runSkill(args[1:], out, diagnostic)
	default:
		return errors.New("unknown command. Run acc --help")
	}
}

func configPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("ACC configuration requires an absolute directory")
	}
	return filepath.Join(base, "acc", "config.json"), nil
}

func loadConfig() (authConfig, error) {
	p, err := configPath()
	if err != nil {
		return authConfig{}, err
	}
	info, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return authConfig{}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxBody {
		return authConfig{}, errors.New("ACC config must be a private file (0600)")
	}
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return authConfig{}, nil
	}
	if err != nil {
		return authConfig{}, err
	}
	var c authConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return authConfig{}, errors.New("invalid auth config")
	}
	return c, nil
}

func saveConfig(c authConfig) error {
	p, err := configPath()
	if err != nil {
		return err
	}
	if c.API == "" {
		c.API = defaultAPIOrigin()
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Dir(p))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return errors.New("unsafe ACC configuration directory")
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".config-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(append(b, '\n'))
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, p)
}

func defaultAPIOrigin() string {
	if v := os.Getenv("ACC_API_BASE"); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := os.Getenv("ACC_API_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return firstNonEmpty(defaultAPI, "https://api.accrun.dev")
}

func validateOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") ||
		(u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) {
		return errors.New("invalid ACC API origin")
	}
	return nil
}

func runAuth(args []string, out, diagnostic io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: acc auth login|status")
	}
	switch args[0] {
	case "login":
		fs := flag.NewFlagSet("auth login", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		token := fs.String("token", os.Getenv("ACC_TOKEN"), "")
		api := fs.String("api", defaultAPIOrigin(), "")
		if err := fs.Parse(args[1:]); err != nil {
			return errors.New("invalid login flags")
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected login arguments")
		}
		if strings.TrimSpace(*token) == "" || strings.ContainsAny(*token, "\r\n") {
			return errors.New("supply ACC_TOKEN through a secret manager")
		}
		if err := validateOrigin(*api); err != nil {
			return err
		}
		if err := saveConfig(authConfig{Token: strings.TrimSpace(*token), API: strings.TrimRight(*api, "/")}); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Authentication saved")
		return err
	case "status":
		if len(args) != 1 {
			return errors.New("usage: acc auth status")
		}
		c, err := loadConfig()
		if err != nil {
			return err
		}
		api := c.API
		if api == "" {
			api = defaultAPIOrigin()
		}
		if validateOrigin(api) != nil {
			return errors.New("invalid stored API")
		}
		_, err = fmt.Fprintf(out, "authenticated=%t\napi=%s\n", c.Token != "", apiHost(api))
		return err
	default:
		return errors.New("unknown auth command. Run acc --help")
	}
}

func standaloneClientFromFlags(args []string, name string) (*standaloneClient, []string, error) {
	c, err := loadConfig()
	if err != nil {
		return nil, nil, err
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	api := fs.String("api", firstNonEmpty(os.Getenv("ACC_API_BASE"), os.Getenv("ACC_API_URL"), c.API, defaultAPIOrigin()), "")
	token := fs.String("token", os.Getenv("ACC_TOKEN"), "")
	if err := fs.Parse(args); err != nil {
		return nil, nil, errors.New("invalid flags")
	}
	if *token == "" && sameAPI(*api, c.API) {
		*token = c.Token
	}
	if strings.TrimSpace(*token) == "" {
		return nil, nil, errors.New("not authenticated, run acc auth login")
	}
	if err := validateOrigin(*api); err != nil {
		return nil, nil, err
	}
	return &standaloneClient{base: strings.TrimRight(*api, "/"), token: *token, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, fs.Args(), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c *standaloneClient) stream(method, path string, body []byte, out io.Writer) error {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid ACC request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if path == "/v1/acc/previews" {
		key := os.Getenv("ACC_IDEMPOTENCY_KEY")
		if key == "" {
			key = rand.Text()
		}
		req.Header.Set("Idempotency-Key", key)
	}
	if org := os.Getenv("ACC_ORG_ID"); org != "" {
		req.Header.Set("X-ACC-Org", org)
	}
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return errors.New("ACC request failed. Check the endpoint and network.")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("ACC API returned HTTP %d", res.StatusCode)
	}
	if _, err := io.CopyBuffer(out, res.Body, make([]byte, 16<<10)); err != nil {
		return errors.New("Incomplete ACC response")
	}
	return nil
}

func runStandaloneAPI(args []string, method, path string, body []byte, out io.Writer) error {
	c, rest, err := standaloneClientFromFlags(args, "acc "+path)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return errors.New("unexpected arguments")
	}
	return c.stream(method, path, body, out)
}

func runSandbox(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: acc sandbox list|create|get|stop")
	}
	action := args[0]
	c, rest, err := standaloneClientFromFlags(args[1:], "acc sandbox "+action)
	if err != nil {
		return err
	}
	var method, path string
	var body []byte
	switch action {
	case "list":
		if len(rest) != 0 {
			return errors.New("unexpected sandbox list arguments")
		}
		method, path = "GET", "/v1/acc/sandboxes"
	case "create":
		method, path = "POST", "/v1/acc/sandboxes"
		body = []byte("{}")
		if len(rest) > 1 {
			return errors.New("sandbox create accepts one JSON object")
		}
		if len(rest) == 1 {
			body = []byte(rest[0])
		}
		if len(body) > maxBody || !json.Valid(body) || len(bytes.TrimSpace(body)) == 0 || bytes.TrimSpace(body)[0] != '{' {
			return errors.New("expected a JSON object up to 1 MiB")
		}
		if err := validateSandboxMemoryMode(body); err != nil {
			return err
		}
	case "get", "stop":
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" || rest[0] == "." || rest[0] == ".." || strings.ContainsAny(rest[0], "/?#%\\") {
			return errors.New("a safe sandbox id is required")
		}
		path = "/v1/acc/sandboxes/" + rest[0]
		method = "GET"
		if action == "stop" {
			method = "POST"
			path += "/stop"
		}
	default:
		return errors.New("unknown sandbox command. Run acc --help")
	}
	return c.stream(method, path, body, out)
}

func runSession(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: acc session list|create|attach|stop|sleep|wake ID")
	}
	action := args[0]
	c, rest, err := standaloneClientFromFlags(args[1:], "acc session "+action)
	if err != nil {
		return err
	}
	var method, path string
	var body []byte
	switch action {
	case "list":
		if len(rest) != 0 {
			return errors.New("unexpected arguments")
		}
		method = "GET"
		path = "/v1/agent-sessions"
	case "create":
		method = "POST"
		path = "/v1/agent-sessions"
		body = []byte("{}")
		if len(rest) > 1 {
			return errors.New("session create accepts one JSON object")
		}
		if len(rest) == 1 {
			body = []byte(rest[0])
		}
	case "attach", "stop", "sleep", "wake":
		if len(rest) != 1 || rest[0] == "" || strings.ContainsAny(rest[0], "/\\?#%") {
			return errors.New("a safe session id is required")
		}
		method = "POST"
		path = "/v1/agent-sessions/" + rest[0] + "/" + action
	default:
		return errors.New("unknown session command")
	}
	return c.stream(method, path, body, out)
}

func dispatchProxy(args []string, out, diagnostic io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "start", "status", "stop", "detach", "handoff", "browser":
			return runProxy(args, out, diagnostic)
		}
	}
	return runRemoteProxy(args, out)
}

func runRemoteProxy(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: acc proxy get|enable|disable|test")
	}
	action := args[0]
	c, rest, err := standaloneClientFromFlags(args[1:], "acc proxy "+action)
	if err != nil {
		return err
	}
	var method, path string
	var body []byte
	switch action {
	case "get", "status":
		if len(rest) != 0 {
			return errors.New("unexpected arguments")
		}
		method = "GET"
		path = "/v1/me/proxy"
	case "enable":
		if len(rest) != 1 {
			return errors.New("proxy enable requires a safe device label")
		}
		method = "PUT"
		path = "/v1/me/proxy"
		body = []byte(`{"mode":"personal_pc_proxy","device_label":"` + strings.ReplaceAll(rest[0], `"`, `_`) + `"}`)
	case "disable":
		if len(rest) != 0 {
			return errors.New("unexpected arguments")
		}
		method = "PUT"
		path = "/v1/me/proxy"
		body = []byte(`{"mode":"off","device_label":""}`)
	case "test":
		if len(rest) != 0 {
			return errors.New("unexpected arguments")
		}
		method = "POST"
		path = "/v1/me/proxy/test"
	default:
		return errors.New("unknown proxy command")
	}
	return c.stream(method, path, body, out)
}

func validateSandboxMemoryMode(body []byte) error {
	var input struct {
		MemoryMode string `json:"memory_mode"`
		Profile    string `json:"profile"`
	}
	if err := json.Unmarshal(body, &input); err != nil {
		return errors.New("expected a JSON object up to 1 MiB")
	}
	if input.MemoryMode != "" && input.Profile != "" && input.MemoryMode != input.Profile {
		return errors.New("memory_mode and profile must match")
	}
	mode := input.MemoryMode
	if mode == "" {
		mode = input.Profile
	}
	if mode != "" && mode != "agent_compressed" && mode != "dedicated_uncompressed" {
		return errors.New("memory_mode must be agent_compressed or dedicated_uncompressed")
	}
	return nil
}

func runSkill(args []string, out, diagnostic io.Writer) error {
	if len(args) == 0 || args[0] != "install" {
		return errors.New("usage: acc skill install --agent all|orca|claude|codex|cursor|opencode|gemini")
	}
	fs := flag.NewFlagSet("skill install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	agent := fs.String("agent", "codex", "")
	dir := fs.String("dir", "", "")
	dry := fs.Bool("dry-run", false, "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return errors.New("invalid skill arguments")
	}
	if *dir != "" {
		root, err := filepath.Abs(*dir)
		if err != nil || !within(root, home) {
			return errors.New("skill directory must be inside the user home directory")
		}
		if *dry {
			_, err = fmt.Fprintln(out, filepath.Join(root, "acc", "SKILL.md"))
			return err
		}
		target := filepath.Join(root, "acc", "SKILL.md")
		if err := installSkill(home, target, false, io.Discard); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, target)
		return err
	}
	targets, err := agentSkillTargets(home, *agent)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if err := installSkill(home, target, *dry, io.Discard); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, target); err != nil {
			return err
		}
	}
	return nil
}

func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (o options) request(action string, in io.Reader) (*http.Request, error) {
	if o.api == "" {
		o.api = defaultAPI
	}
	u, err := url.Parse(o.api)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(o.api, "#") || (u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) {
		return nil, errors.New("set --api-url or ACC_API_URL to an HTTPS base URL")
	}
	if o.token == "" || o.org == "" || o.project == "" {
		return nil, errors.New("set ACC_TOKEN, ACC_ORG_ID and ACC_PROJECT_ID")
	}

	method, path := "GET", "/v1/services"
	switch action {
	case "list", "create":
		if o.id != "" {
			return nil, errors.New("unexpected --id")
		}
		if action == "create" {
			method = "POST"
		}
	case "get", "operation", "logs", "usage", "config", "deploy", "restart", "stop", "rollback", "exec":
		if strings.TrimSpace(o.id) == "" || o.id == "." || o.id == ".." || strings.ContainsAny(o.id, "/?#%\\") {
			return nil, errors.New("provide a valid --id")
		}
		path += "/" + o.id
		if action == "operation" {
			path = "/v1/operations/" + o.id
		} else if action != "get" {
			path += "/" + action
		}
		switch action {
		case "config":
			method = "PATCH"
		case "deploy", "restart", "stop", "rollback", "exec":
			method = "POST"
		}
	default:
		return nil, errors.New("unknown action. Run acc --help")
	}
	if method != "GET" && o.key == "" {
		return nil, errors.New("mutation requires --idempotency-key")
	}
	if (action == "rollback" || action == "exec" || action == "config") && o.body == "" {
		return nil, errors.New("action requires --json OBJECT|-")
	}
	if method == "GET" && o.body != "" {
		return nil, errors.New("unexpected --json")
	}
	body, err := o.payload(action, in)
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	if action != "create" {
		u.RawQuery = url.Values{"org_id": {o.org}, "project_id": {o.project}}.Encode()
	}
	req, err := http.NewRequest(method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid request URL")
	}
	req.Header.Set("Authorization", "Bearer "+o.token)
	req.Header.Set("Accept", "application/json")
	if method != "GET" {
		req.Header.Set("Idempotency-Key", o.key)
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	return req, nil
}

const maxBody = 1 << 20

func (o options) payload(action string, in io.Reader) ([]byte, error) {
	if o.body == "" {
		if action != "create" {
			return nil, nil
		}
		o.body = "{}"
	}
	var data []byte
	if o.body == "-" {
		var err error
		data, err = io.ReadAll(io.LimitReader(in, maxBody+1))
		if err != nil {
			return nil, errors.New("cannot read --json from stdin")
		}
	} else {
		data = []byte(o.body)
	}
	invalid := errors.New("expected a JSON object up to 1 MiB including scope")
	if len(data) > maxBody || !json.Valid(data) || bytes.TrimSpace(data)[0] != '{' {
		return nil, invalid
	}
	if action == "create" {
		var decl map[string]json.RawMessage
		if err := json.Unmarshal(data, &decl); err != nil {
			return nil, invalid
		}
		// Match the server's case-insensitive JSON field lookup.
		for name := range decl {
			if strings.EqualFold(name, "org_id") || strings.EqualFold(name, "project_id") {
				delete(decl, name)
			}
		}
		decl["org_id"], _ = json.Marshal(o.org)
		decl["project_id"], _ = json.Marshal(o.project)
		var err error
		data, err = json.Marshal(decl)
		if err != nil || len(data) > maxBody {
			return nil, invalid
		}
	}
	return data, nil
}

func runPreview(args []string, out io.Writer) error {
	if len(args) < 1 {
		return errors.New("expected preview start, status or stop")
	}
	c, rest, err := standaloneClientFromFlags(args[1:], "acc preview")
	if err != nil {
		return err
	}
	org, project := os.Getenv("ACC_ORG_ID"), os.Getenv("ACC_PROJECT_ID")
	if org == "" || project == "" {
		return errors.New("set ACC_ORG_ID and ACC_PROJECT_ID")
	}
	if args[0] == "operation" {
		if len(rest) != 1 || len(rest[0]) != 26 || strings.Trim(rest[0], "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
			return errors.New("invalid operation ID")
		}
		return c.stream("GET", "/v1/acc/previews/operations/"+rest[0], nil, out)
	}
	if len(rest) < 3 {
		return errors.New("expected run ID, worktree and port")
	}
	payload := map[string]any{"action": args[0], "run_id": rest[0], "worktree": rest[1], "org_id": org, "project_id": project}
	switch args[0] {
	case "start":
		if (len(rest) != 4 && len(rest) != 5) || (rest[2] != "next" && rest[2] != "vite" && rest[2] != "fastapi") {
			return errors.New("expected RUN TREE next|vite|fastapi PORT")
		}
		port, err := strconv.Atoi(rest[3])
		if err != nil || port < 1024 || port == 5432 || port > 65535 {
			return errors.New("invalid preview port")
		}
		payload["framework"], payload["port"] = rest[2], port
		if len(rest) == 5 {
			ttl, err := strconv.Atoi(rest[4])
			if err != nil || ttl < 1 || ttl > 900 {
				return errors.New("invalid preview lifetime")
			}
			payload["ttl_seconds"] = ttl
		}
	case "status", "stop":
		port, err := strconv.Atoi(rest[2])
		if len(rest) != 3 || err != nil || port < 1024 || port == 5432 || port > 65535 {
			return errors.New("expected RUN TREE PORT")
		}
		payload["port"] = port
	default:
		return errors.New("unknown preview command")
	}
	body, _ := json.Marshal(payload)
	return c.stream("POST", "/v1/acc/previews", body, out)
}
