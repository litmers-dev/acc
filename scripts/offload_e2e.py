"""Opt-in L2-ACC-Lab check. Run from an approved fixture's checkout."""
import argparse
import concurrent.futures
import json
import os
import re
import subprocess
import uuid


def run(args, sha, action, reuse):
    run_id = str(uuid.uuid4())
    command = [args.cli, "offload", "--repo", args.repo, "--sha", sha, "--run-id", run_id, "--wait"]
    if reuse:
        command.append("--reuse")
    row = {"run_id": run_id, "success": False, "decision": None, "job": None}
    try:
        proc = subprocess.run(command + [action], capture_output=True, timeout=1010, check=False)
        row["returncode"] = proc.returncode
        data = json.loads(proc.stdout)
        row.update(job=data.get("uid") or data.get("producer_job_id"), decision=data.get("reuse_decision"))
        result = data.get("workload_result") or {}
        if (proc.returncode == 0 and data["run_id"] == run_id and row["job"]
                and data["status"] == "completed" and result["exit_code"] == 0):
            digest = result["artifact_digest" if action == "build" else "result_digest"]
            row.update(success=bool(re.fullmatch("sha256:[a-f0-9]{64}", digest)), digest=digest)
    except (TypeError, AttributeError, ValueError, KeyError, OSError, subprocess.TimeoutExpired):
        pass  # Count failed or incomplete runs, never emit raw responses.
    return row


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--cli", default="acc")
    parser.add_argument("--repo", required=True)
    parser.add_argument("--sha", required=True)
    parser.add_argument("--changed", required=True)
    args = parser.parse_args()
    if os.getenv("ACC_OFFLOAD_LAB") != "approved" or not all(os.getenv(k) for k in (
            "ACC_API_URL", "ACC_SESSION", "ACC_TOKEN", "ACC_PROJECT_ID", "ACC_ORG_ID", "ACC_IMAGE_DIGEST")):
        parser.error("requires an approved isolated lab, scoped create token and owner read session")
    if not all(re.fullmatch("[a-f0-9]{40}", s) for s in (args.sha, args.changed)):
        parser.error("provide two full commit IDs")
    paths = subprocess.check_output(["git", "diff", "--name-only", "-z", args.sha, args.changed, "--"]).split(b"\0")
    if len(paths) != 2 or (args.repo == "backend-go" and not paths[0].startswith(b"backend-go/")):
        parser.error("fixture must change exactly one source file")
    before = run(args, args.sha, "build", False)
    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        requests = list(pool.map(lambda _: run(args, args.sha, "build", True), range(8)))
    replay = run(args, args.sha, "build", True)
    changed = run(args, args.changed, "build", True)
    test = run(args, args.sha, "test", False)
    jobs = {row["job"] for row in requests}
    report = {"baseline": before, "parallel": requests, "replay": replay, "changed": changed, "test": test}
    ok = (all(r["success"] for r in [before, *requests, replay, changed, test])
          and len(jobs) == 1 and sum(r["decision"] == "miss" for r in requests) == 1
          and replay["decision"] == "hit" and replay["job"] in jobs
          and all(r["digest"] == before["digest"] for r in [*requests, replay])
          and changed["decision"] == "miss" and test["decision"] == "off"
          and len({before["job"], replay["job"], changed["job"], test["job"]}) == 4)
    print(json.dumps(dict(report, passed=ok)))
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
