"""Compare this module and a single-file Go baseline on Darwin or Linux."""
import argparse
import http.server
import json
import os
from pathlib import Path
import platform
import statistics
import subprocess
import tempfile
import threading
import time


ROOT = Path(__file__).resolve().parent
HOST = platform.system()
TARGETS = ["darwin-arm64", "linux-amd64", "linux-arm64"]
ENV = dict(os.environ, GOWORK="off", CGO_ENABLED="0")
# Use synthetic context. Avoid inheriting proxy, token or runtime tuning settings.
RUNTIME = dict(PATH=os.environ["PATH"], ACC_TOKEN="fixture", ACC_ORG_ID="o", ACC_PROJECT_ID="p")


def build(folder, name, src, native):
    sizes = {}
    for target in TARGETS:
        system, arch = target.split("-")
        env = dict(ENV, GOOS=system, GOARCH=arch)
        sizes[target] = {}
        tags = ["-tags=nethttpomithttp2"] if name == "cli" else []
        for mode, flags in [("raw", []), ("stripped", ["-ldflags=-s -w"])]:
            exe = folder / f"{name}-{target}-{mode}"
            subprocess.run(["go", "build", "-p", "2", "-trimpath", "-buildvcs=false",
                            *tags, *flags, "-o", exe, src], cwd=ROOT, env=env, check=True)
            sizes[target][mode] = exe.stat().st_size
            if mode == "stripped" and target == native:
                binary = exe
    return binary, sizes


def launch(exe, args, **extra):
    return subprocess.Popen([exe, *args], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL, env=dict(RUNTIME, **extra))


def finish(proc, expected=0):
    _, status, usage = os.wait4(proc.pid, 0)
    proc.returncode = os.waitstatus_to_exitcode(status)
    if proc.returncode != expected:
        raise RuntimeError(f"unexpected exit {proc.returncode} for {proc.args}")
    return usage.ru_maxrss // (1024 if HOST == "Darwin" else 1)


def cold(exe, args, expected, **extra):
    samples = []
    for _ in range(31):
        start = time.perf_counter_ns()
        finish(launch(exe, args, **extra), expected)
        samples.append((time.perf_counter_ns() - start) / 1e6)
    return dict(exit=expected, median_ms=round(statistics.median(samples), 3),
                p95_ms=round(sorted(samples)[29], 3))


class Server(http.server.ThreadingHTTPServer):
    request_queue_size = 128
    daemon_threads = True


class EmptyList(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if not self.path.startswith("/v1/services?"):
            self.send_error(404)
            return
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"items":[]}')


def snapshot(procs):
    pids = ",".join(str(p.pid) for p in procs)
    rows = subprocess.check_output(["ps", "-o", "rss=", "-p", pids], text=True)
    values = list(map(int, rows.split()))
    if len(values) != len(procs) or min(values) <= 0:
        raise RuntimeError("incomplete RSS sample")
    return sum(values)


def request(exe, count, size):
    ready = threading.Barrier(count + 1, timeout=20)
    release = threading.Event()
    body = b'{"lines":["' + b"x" * size + b'"]}'

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_GET(self):
            if not self.path.startswith("/v1/services/s/logs?"):
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            # Hold the idle client before byte one and all fan-out clients halfway.
            split = 0 if count == 1 else len(body) // 2
            self.wfile.write(body[:split])
            self.wfile.flush()
            ready.wait()
            release.wait(20)
            for offset in range(split, len(body), 16384):
                self.wfile.write(body[offset:offset+16384])

    with Server(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        procs = []
        try:
            for _ in range(count):
                procs.append(launch(exe, ["service", "logs", "--id", "s"],
                                    ACC_API_URL=f"http://127.0.0.1:{server.server_port}"))
            ready.wait()
            time.sleep(0.15)
            rss = snapshot(procs)
            release.set()
            peaks = [finish(proc) for proc in procs]
            return dict(held_sum_kib=rss, max_peak_kib=max(peaks), clients=len(peaks),
                        response_bytes=len(body))
        finally:
            release.set()
            for proc in procs:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()
            server.shutdown()
            thread.join()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=Path, help="path to the old main.go")
    args = parser.parse_args()
    native = subprocess.check_output(["go", "env", "GOOS", "GOARCH"], cwd=ROOT,
                                     env=ENV, text=True).strip().replace("\n", "-")
    if native not in TARGETS:
        parser.error("run on a supported release platform")
    sources = {"cli": ".", "cli-default-transport": "."}
    if args.baseline:
        sources["baseline"] = args.baseline.resolve()
    with tempfile.TemporaryDirectory(dir=ROOT) as tmp:
        builds = {k: build(Path(tmp), k, src, native) for k, src in sources.items()}
        for name, (exe, sizes) in builds.items():
            result = dict(name=name, native=native, bytes=sizes)
            for arg in ("--version", "--help"):
                result[arg] = cold(exe, [arg], int(name == "baseline"))
            with Server(("127.0.0.1", 0), EmptyList) as server:
                thread = threading.Thread(target=server.serve_forever, daemon=True)
                thread.start()
                try:
                    result["list"] = cold(exe, ["service", "list"], 0,
                                          ACC_API_URL=f"http://127.0.0.1:{server.server_port}")
                finally:
                    server.shutdown()
                    thread.join()
            result["stream"] = request(exe, 1, 16 << 20)
            result["concurrent"] = request(exe, 100, 128 << 10)
            print(json.dumps(result, indent=2), flush=True)


if __name__ == "__main__":
    main()
