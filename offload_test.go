package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOffloadDetection(t *testing.T) {
	for tool, files := range map[string][]string{
		"go": {"go.mod"}, "cargo": {"Cargo.toml", "Cargo.lock"}, "nx": {"nx.json", "package.json", "package-lock.json"},
		"turbo": {"turbo.json", "package.json", "package-lock.json"}, "gradle": {"gradlew", "settings.gradle"},
		"android": {"gradlew", "settings.gradle.kts", "app/src/main/AndroidManifest.xml"},
	} {
		t.Run(tool, func(t *testing.T) {
			got, err := detectOffload(files, "")
			if err != nil || got != tool {
				t.Fatalf("got %s %v", got, err)
			}
		})
	}
	for _, files := range [][]string{{"nx.json"}, {"go.mod", "Cargo.toml", "Cargo.lock"}, {"gradlew"}} {
		if _, err := detectOffload(files, ""); err == nil {
			t.Fatal("ambiguous or incomplete", files)
		}
	}
	if got, err := detectOffload([]string{"go.mod", "Cargo.toml", "Cargo.lock"}, "cargo"); err != nil || got != "cargo" {
		t.Fatal(got, err)
	}
	if err := runOffload([]string{"--repo", "org/sample", "--run-id", "id", "--reuse", "test"}, io.Discard); err == nil {
		t.Fatal("test reuse")
	}
}

func TestOffloadReceipt(t *testing.T) {
	r := offloadRequest{Organization: "org", Project: "proj", Run: "run", Image: "pinned", Runner: "offload-go-build", Reuse: "on"}
	for _, mode := range []string{"ok", "wrong-job", "failed", "missing", "wrong-org", "binding"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				if q.Method == "POST" {
					var input offloadRequest
					if q.Header.Get("Idempotency-Key") != "run" || q.URL.Path != "/v1/acc/agent-runs" || q.Header.Get("Authorization") != "Bearer fixture" || q.Header.Get("Cookie") != "" || json.NewDecoder(q.Body).Decode(&input) != nil || input != r {
						t.Error("bad create")
					}
					if mode == "binding" {
						w.WriteHeader(409)
						return
					}
					fmt.Fprint(w, `{"organization_id":"org","project_id":"proj","run_id":"run","image_digest":"pinned","status":"running","producer_run_id":"producer","producer_job_id":"job","reuse_decision":"subscribe"}`)
					return
				}
				if q.Method != "GET" || q.URL.RequestURI() != "/v1/acc/agent-runs/run?project_id=proj" || q.Header.Get("Cookie") != "acc_session=owner" || q.Header.Get("Authorization") != "" || q.Header.Get("X-ACC-Org") != "org" {
					t.Error("bad read")
				}
				uid, org, code := "job", "org", 0
				if mode == "wrong-job" {
					uid = "other"
				}
				if mode == "wrong-org" {
					org = "other"
				}
				if mode == "failed" {
					code = 1
				}
				digest := "sha256:" + strings.Repeat("a", 64)
				if mode == "missing" {
					digest = ""
				}
				fmt.Fprintf(w, `{"organization_id":%q,"project_id":"proj","run_id":"run","image_digest":"pinned","status":"completed","producer_run_id":"producer","producer_job_id":%q,"reuse_decision":"subscribe","workload_result":{"wall_seconds":2,"cpu_seconds":1,"log_digest":%q,"result_digest":%q,"exit_code":%d}}`, org, uid, digest, digest, code)
			}))
			defer server.Close()
			c := standaloneClient{base: server.URL, http: server.Client(), token: "fixture"}
			var out bytes.Buffer
			err := c.offload(r, "owner", &out, 0)
			if (err == nil) != (mode == "ok") || strings.Contains(out.String(), "fixture") || strings.Contains(out.String(), "owner") {
				t.Fatal(mode, err)
			}
		})
	}
}

func TestOffloadPlanOnlyAndReplan(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"ACC_TOKEN", "ACC_ORG_ID", "ACC_PROJECT_ID", "ACC_IMAGE_DIGEST"} {
		t.Setenv(key, "fixture")
	}
	if err := os.WriteFile("go.mod", []byte("module fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "go.mod"}, {"-c", "user.name=fixture", "-c", "user.email=fixture@example.org", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture"}} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	var plans, creates atomic.Int32
	var dirty atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var r offloadRequest
		if err := json.NewDecoder(req.Body).Decode(&r); err != nil {
			t.Error(err)
			return
		}
		if r.Runner != "offload-go-build" || !receiptDigest.MatchString(r.Options.Lock) {
			t.Error("missing manifest")
		}
		response := offloadReceipt{Organization: r.Organization, Project: r.Project, Run: r.Run, Image: r.Image, Status: "planned", Plan: &offloadPlan{ID: "plan-id", Commands: new(int)}}
		if r.Options.PlanOnly {
			plans.Add(1)
			if req.Header.Get("Idempotency-Key") != "" {
				t.Error("mutation key on plan")
			}
			if dirty.Load() {
				if err := os.WriteFile("new.go", []byte("package fixture"), 0600); err != nil {
					t.Error(err)
				}
			}
		} else {
			creates.Add(1)
			if req.Header.Get("Idempotency-Key") != "run" || r.Options.PlanID != "plan-id" {
				t.Error("missing binding")
			}
			response.Status = "running"
			response.Decision = "off"
			response.Job = "job"
		}
		json.NewEncoder(w).Encode(response)
	}))
	defer srv.Close()
	t.Setenv("ACC_API_URL", srv.URL)
	flags := []string{"--run-id", "run", "--repo", "team/fixture"}
	if err := runOffload(append(flags, "--plan-only", "build"), io.Discard); err != nil || plans.Load() != 1 || creates.Load() != 0 {
		t.Fatal("plan side effects", err)
	}
	if err := runOffload(append(flags, "--plan-id", "old", "build"), io.Discard); err == nil || creates.Load() != 0 {
		t.Fatal("stale plan")
	}
	if err := runOffload(append(flags, "build"), io.Discard); err != nil || creates.Load() != 1 {
		t.Fatal("execute", err)
	}
	dirty.Store(true)
	if err := runOffload(append(flags, "build"), io.Discard); err == nil || creates.Load() != 1 {
		t.Fatal("untracked input executed")
	}
	if err := os.WriteFile("go.mod", []byte("module changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotOffload("HEAD", offloadOptions{})
	if err != nil || !snap.Dirty || !snap.Untracked {
		t.Fatal("worktree state", err)
	}
}
