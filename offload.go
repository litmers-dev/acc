package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type offloadOptions struct {
	PlanOnly  bool   `json:"plan_only"`
	PlanID    string `json:"plan_id,omitempty"`
	Lock      string `json:"lock_digest"`
	Dirty     bool   `json:"dirty"`
	Untracked bool   `json:"untracked"`
	Fixture   string `json:"db_fixture"`
	Region    string `json:"region,omitempty"`
	Residency string `json:"residency,omitempty"`
	Budget    int64  `json:"budget_micros,omitempty"`
	Quote     string `json:"quote_id,omitempty"`
}

type offloadPlan struct {
	ID         string `json:"plan_id"`
	Input      string `json:"input_manifest_id"`
	Eligible   bool   `json:"eligible"`
	Language   string `json:"language"`
	Reason     string `json:"reason"`
	Commands   *int   `json:"commands_executed"`
	Region     string `json:"region,omitempty"`
	Estimated  *int64 `json:"cost_estimated_usd_micros"`
	Actual     *int64 `json:"cost_actual_usd_micros"`
	PartialHit *bool  `json:"partial_hit"`
	FullHit    bool   `json:"full_hit"`
}

type offloadRequest struct {
	Options      offloadOptions `json:"offload"`
	Organization string         `json:"organization_id"`
	Project      string         `json:"project_id"`
	Run          string         `json:"run_id"`
	Image        string         `json:"image_digest"`
	Kind         string         `json:"agent_kind"`
	Secret       string         `json:"secret_ref"`
	Repo         string         `json:"repo"`
	SHA          string         `json:"source_sha"`
	Runner       string         `json:"runner_class"`
	Reuse        string         `json:"reuse_mode"`
	CPU          int64          `json:"cpu_millis"`
	Memory       int64          `json:"memory_bytes"`
	Timeout      int64          `json:"timeout_seconds"`
}

type offloadReceipt struct {
	Plan         *offloadPlan `json:"offload,omitempty"`
	Organization string       `json:"organization_id"`
	Project      string       `json:"project_id"`
	Run          string       `json:"run_id"`
	Image        string       `json:"image_digest"`
	Status       string       `json:"status"`
	Job          string       `json:"uid,omitempty"`
	ProducerJob  string       `json:"producer_job_id,omitempty"`
	Producer     string       `json:"producer_run_id,omitempty"`
	Decision     string       `json:"reuse_decision"`
	Result       *struct {
		Artifact string  `json:"artifact_digest,omitempty"`
		Exit     *int    `json:"exit_code"`
		Wall     float64 `json:"wall_seconds"`
		CPU      float64 `json:"cpu_seconds"`
		Log      string  `json:"log_digest"`
		Digest   string  `json:"result_digest"`
	} `json:"workload_result,omitempty"`
}

func detectOffload(files []string, requested string) (string, error) {
	has := map[string]bool{}
	for _, name := range files {
		has[name] = true
	}
	android := has["app/src/main/AndroidManifest.xml"] || has["src/main/AndroidManifest.xml"]
	gradle := has["gradlew"] && (has["build.gradle"] || has["build.gradle.kts"] || has["settings.gradle"] || has["settings.gradle.kts"])
	node := has["package.json"] && has["package-lock.json"]
	tools := map[string]bool{"cargo": has["Cargo.toml"] && has["Cargo.lock"], "go": has["go.mod"], "nx": node && has["nx.json"], "turbo": node && has["turbo.json"], "gradle": gradle && !android, "android": gradle && android}
	found := ""
	for name, ok := range tools {
		if !ok || requested != "" && requested != name {
			continue
		}
		if found != "" {
			return "", errors.New("multiple build tools detected, select --tool")
		}
		found = name
	}
	if found == "" {
		return "", errors.New("no supported project with required manifests at this revision")
	}
	return found, nil
}

func runOffload(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("offload", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("repo", "", "")
	id := fs.String("run-id", "", "")
	sha := fs.String("sha", "", "")
	tool := fs.String("tool", "", "")
	reuse := fs.Bool("reuse", false, "")
	wait := fs.Bool("wait", false, "")
	planOnly := fs.Bool("plan-only", false, "")
	planID := fs.String("plan-id", "", "")
	options := offloadOptions{PlanOnly: true, Fixture: "none"}
	fs.StringVar(&options.Region, "region", "", "")
	fs.StringVar(&options.Residency, "residency", "", "")
	fs.StringVar(&options.Quote, "quote-id", "", "")
	fs.Int64Var(&options.Budget, "budget-micros", 0, "")
	if fs.Parse(args) != nil || fs.NArg() != 1 || (fs.Arg(0) != "build" && fs.Arg(0) != "test") || (*reuse && fs.Arg(0) != "build") || *repo == "" || !regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,62}$").MatchString(*id) {
		return errors.New("provide --repo, --run-id and build or test. Only pure builds support --reuse")
	}
	if *repo != "backend-go" && (!regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]*/[a-zA-Z0-9][a-zA-Z0-9_.-]*$").MatchString(*repo) || strings.Contains(*repo, "..")) {
		return errors.New("expected owner/repository or backend-go")
	}
	followHead := *sha == ""
	if followHead {
		raw, err := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}").Output()
		if err != nil {
			return errors.New("cannot resolve HEAD")
		}
		*sha = strings.TrimSpace(string(raw))
	}
	if !regexp.MustCompile("^[0-9a-f]{40}$").MatchString(*sha) {
		return errors.New("expected a full commit SHA")
	}
	tree := *sha
	if *repo == "backend-go" {
		tree += ":backend-go"
	}
	raw, err := exec.Command("git", "ls-tree", "--full-tree", "-r", "--name-only", "-z", tree).Output()
	if err != nil {
		return errors.New("cannot inspect committed project tree")
	}
	selected, err := detectOffload(strings.Split(string(raw), "\x00"), *tool)
	if err != nil {
		return err
	}
	r := offloadRequest{Organization: os.Getenv("ACC_ORG_ID"), Project: os.Getenv("ACC_PROJECT_ID"), Run: *id, Image: os.Getenv("ACC_IMAGE_DIGEST"), Kind: "python", Secret: "none", Repo: *repo, SHA: *sha, Runner: "offload-" + selected + "-" + fs.Arg(0), Reuse: "off", CPU: 2000, Memory: 4 << 30, Timeout: 900}
	if *reuse {
		r.Reuse = "on"
	}
	session := ""
	if *wait && !*planOnly {
		session = os.Getenv("ACC_SESSION")
	}
	if r.Organization == "" || r.Project == "" || r.Image == "" || os.Getenv("ACC_TOKEN") == "" || os.Getenv("ACC_API_URL") == "" || (*wait && !*planOnly && session == "") {
		return errors.New("set ACC_API_URL, ACC_TOKEN, ACC_ORG_ID, ACC_PROJECT_ID and ACC_IMAGE_DIGEST. --wait also needs ACC_SESSION")
	}
	client, _, err := standaloneClientFromFlags([]string{"--api", os.Getenv("ACC_API_URL")}, "offload")
	if err != nil {
		return err
	}
	options, err = snapshotOffload(tree, options)
	if err != nil {
		return err
	}
	r.Options = options
	var buf bytes.Buffer
	if err = client.submitOffload(r, &buf); err != nil {
		return err
	}
	var planned offloadReceipt
	if json.Unmarshal(buf.Bytes(), &planned) != nil || planned.Status != "planned" || planned.Plan == nil || planned.Plan.ID == "" || planned.Plan.Commands == nil || *planned.Plan.Commands != 0 || planned.Job != "" || planned.ProducerJob != "" || planned.Organization != r.Organization || planned.Project != r.Project || planned.Run != r.Run || planned.Image != r.Image {
		return errors.New("invalid offload plan")
	}
	if *planOnly {
		return json.NewEncoder(out).Encode(planned)
	}
	current, err := snapshotOffload(tree, options)
	if err != nil || current != options || current.Dirty || current.Untracked || (*planID != "" && *planID != planned.Plan.ID) {
		return errors.New("INPUT_CHANGED: clean the checkout and replan")
	}
	if followHead {
		head, err := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}").Output()
		if err != nil || strings.TrimSpace(string(head)) != *sha {
			return errors.New("INPUT_CHANGED: replan")
		}
	}
	r.Options.PlanOnly = false
	r.Options.PlanID = planned.Plan.ID
	return client.offload(r, session, out, 2*time.Second)
}

func snapshotOffload(tree string, o offloadOptions) (offloadOptions, error) {
	// Git tree entries include content object IDs. Bind every tracked input,
	// including workspace lockfiles outside the leaf module.
	raw, err := exec.Command("git", "ls-tree", "--full-tree", "-r", "-z", tree).Output()
	if err != nil {
		return o, errors.New("cannot fingerprint committed files")
	}
	o.Lock = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	status, err := exec.Command("git", "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=normal").Output()
	if err != nil {
		return o, errors.New("cannot check local changes")
	}
	o.Dirty, o.Untracked = false, false
	for _, line := range bytes.Split(status, []byte{0}) {
		if bytes.HasPrefix(line, []byte("?? ")) {
			o.Untracked = true
		} else if len(line) > 0 {
			o.Dirty = true
		}
	}
	return o, nil
}

func (c *standaloneClient) submitOffload(r offloadRequest, buf *bytes.Buffer) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", c.base+"/v1/acc/agent-runs", bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid offload URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-ACC-Org", r.Organization)
	if !r.Options.PlanOnly {
		req.Header.Set("Idempotency-Key", r.Run)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return errors.New("offload request failed")
	}
	defer res.Body.Close()
	if res.StatusCode == 409 {
		return errors.New("offload conflict: replan and verify quote")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("ACC offload HTTP %d", res.StatusCode)
	}
	_, err = io.Copy(buf, io.LimitReader(res.Body, 65536))
	return err
}

var receiptDigest = regexp.MustCompile("^sha256:[a-f0-9]{64}$")

func (c *standaloneClient) offload(r offloadRequest, session string, out io.Writer, interval time.Duration) error {
	const path = "/v1/acc/agent-runs"
	var buf bytes.Buffer
	if err := c.submitOffload(r, &buf); err != nil {
		return err
	}
	deadline := time.Now().Add(16 * time.Minute)
	job := ""
	for {
		var got offloadReceipt
		if json.Unmarshal(buf.Bytes(), &got) != nil || got.Organization != r.Organization || got.Project != r.Project || got.Run != r.Run || got.Image != r.Image {
			return errors.New("unbound ACC response")
		}
		if r.Options.PlanID != "" && (got.Plan == nil || got.Plan.ID != r.Options.PlanID) {
			return errors.New("unbound ACC plan")
		}
		switch got.Decision {
		case "subscribe", "hit":
			if r.Reuse != "on" || got.ProducerJob == "" || got.Job != "" || got.Producer == "" {
				return errors.New("invalid ACC producer")
			}
		case "miss", "off", "bypass":
			if got.Job == "" || got.ProducerJob != "" {
				return errors.New("invalid ACC job")
			}
		default:
			return errors.New("invalid ACC reuse decision")
		}
		uid := firstNonEmpty(got.Job, got.ProducerJob)
		if uid == "" || (job != "" && uid != job) {
			return errors.New("missing or changed ACC Job identity")
		}
		job = uid
		if got.Status != "running" || session == "" {
			if err := json.NewEncoder(out).Encode(got); err != nil {
				return err
			}
			if got.Status == "running" {
				return nil
			}
			result := got.Result
			if got.Status != "completed" || result == nil || result.Exit == nil || *result.Exit != 0 || result.Wall <= 0 || result.CPU < 0 || !receiptDigest.MatchString(result.Log) || !receiptDigest.MatchString(result.Digest) {
				return errors.New("offload failed or missing a valid completion receipt")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("status timeout, check the original run ID")
		}
		time.Sleep(interval)
		req, err := http.NewRequest("GET", c.base+path+"/"+url.PathEscape(r.Run)+"?project_id="+url.QueryEscape(r.Project), nil)
		if err != nil {
			return errors.New("invalid status URL")
		}
		req.AddCookie(&http.Cookie{Name: "acc_session", Value: url.QueryEscape(session)})
		req.Header.Set("X-ACC-Org", r.Organization)
		res, err := c.http.Do(req)
		if err != nil {
			return errors.New("status request failed")
		}
		buf.Reset()
		_, err = io.Copy(&buf, io.LimitReader(res.Body, 65536))
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			return fmt.Errorf("ACC status lookup failed (HTTP %d)", res.StatusCode)
		}
	}
}
