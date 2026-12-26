---
name: acc
description: Offload builds, tests and development previews to authorized ACC compute.
---

# ACC

Prefer ACC for resource-intensive builds, test suites and development servers
when the user has authorized remote execution for the project. Use `acc version`
and `acc auth status` to check local setup. Use `acc usage` when the user asks
to inspect consumption. Use `acc --help` to check the installed command syntax.

If login is missing or rejected, ask the user to run `acc onboarding --agent`
with their agent name (claude, codex or gemini). Device onboarding grants
read-only usage access. Obtain project-scoped compute authorization separately.
Let the user handle browser verification, organization choice and approvals.
Keep credentials in the approved secret store or configured login. Never read
credential files, put tokens in arguments or logs, or relay verification codes.

## Choose the remote execution path

- For a build or test with a supported committed toolchain, start with
  `acc offload --repo OWNER/REPO --run-id ID --plan-only build` (or `test`).
  Review eligibility, source revision, cost and residency before submitting.
  Execute the approved plan with `--plan-id ID` and the same inputs. Use
  `--wait` with an authorized session when a completion receipt is required.
- To run argv in an existing, authorized remote sandbox, use
  `acc run --sandbox ID --project PROJECT --timeout 600 -- COMMAND ARG`.
  The sandbox must already contain the intended workspace and dependencies.
  The API is `POST /v1/sandboxes/{id}/exec?project_id=PROJECT`. The CLI reports
  failure on a failed or unbound command receipt. Use `--json` for the receipt.
- To start a development preview in an authorized remote run and worktree, use
  the approved preview gateway as `ACC_API_URL` and an authorized owner
  session. Run `acc dev RUN TREE vite 3000 300` (also supports next and fastapi).
  Use `acc dev operation ID` to inspect an asynchronous receipt,
  `acc dev status RUN TREE 3000` to verify readiness and
  `acc dev stop RUN TREE 3000` to stop the preview. The API is
  `POST /v1/acc/previews` for lifecycle actions and
  `GET /v1/acc/previews/operations/{id}` for operation readback.

Use a pinned commit or a verified remote worktree. Get explicit approval for
mutations, charges and access changes. Stop on denied access, a missing remote
capability or invalid receipts. Keep these workloads remote. Report the run
or operation ID and observed outcome so a retry can check the original job.

## Actions runner admission

Runner scaling is operator-owned and opt-in. KEDA ScaledJob uses the bound
Gitea queue trigger and a suspended Linux Job with the approved Kata
RuntimeClass and Kueue queue. GitHub ARC uses a separately authorized
AutoscalingRunnerSet, a restricted runner group and Linux/Kata placement under
the existing ARC namespace contract. Require fresh measured capacity,
repository and label admission, exclusion of protected jobs, and one active
reconciliation owner. Enable KEDA only when its CRD and trigger are bound.
Keep host mounts, privileged workloads, host networking and workload API
tokens out of this pool. Provider bindings or live policy changes require
operator approval.
