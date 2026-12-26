# ACC CLI

Run one authenticated ACC service request and stream its response to stdout.
The CLI builds with Go 1.24+ and the standard library. No daemon or local
credential store is required.

## Quick start

```sh
go build -o acc .
./acc --version
./acc --help

# Supply ACC_TOKEN from a secret store and set the three context variables.
./acc service list
./acc service logs --id "$SERVICE_ID" >logs.json
./acc service operation get --id "$OPERATION_ID"

# Standalone ACC commands
./acc version
./acc upgrade
# Reads ACC_TOKEN from the environment and saves it for later commands
./acc auth login
./acc auth status
./acc usage
./acc skill install --agent codex
# Install the bundled skill for every supported agent
./acc skill install --agent all
```

| Context | Environment | Override |
| --- | --- | --- |
| Trusted HTTPS API base, without /v1 | ACC_API_URL | --api-url or --api |
| Bearer credential | ACC_TOKEN | --token (visible to process monitors) |
| Organization | ACC_ORG_ID | --org |
| Project | ACC_PROJECT_ID | --project |

Sandbox commands do not work in v0.1.1 because the client does not send the project ID the API requires. Support is planned for v0.1.2.

Place flags before `service` or after the action. A release may embed a public
API origin. Source builds require an explicit endpoint. Only 127.0.0.1 can use
plain HTTP for testing. Redirects fail. Keep endpoint configuration under the
same trust boundary as the token.

| Action | Input |
| --- | --- |
| list | Current organization and project |
| get, logs, usage | --id SERVICE_ID |
| operation [get] | --id OPERATION_ID |
| create | --json declaration object, scope supplied by CLI |
| deploy, restart, stop | --id SERVICE_ID, optional deployment source for deploy |
| rollback, exec, config [update] | --id SERVICE_ID and --json request object |

Every mutation needs a unique `--idempotency-key`. Reuse that key only when
retrying the same request. Pass `--json -` to read one object from stdin, up
to 1 MiB including injected scope. For example, with permission and recent
authentication, submit an exec request with

```sh
printf '%s' '{"argv":["pwd"],"timeout_seconds":10}' |
  ./acc service exec --id "$SERVICE_ID" --idempotency-key "$REQUEST_ID" --json -
```

The response is the server's JSON, byte for byte. Logs are a snapshot. A
successful exec submission can return an asynchronous operation receipt.
Exit 0 means the HTTP transfer succeeded, 1 indicates HTTP, network or copy
failure, and 2 indicates invalid arguments or context. Discard partial output
on failure. Requests time out after 30 seconds. The CLI omits server error
bodies from diagnostics. Treat successful output as potentially sensitive.

## Build and verify

```sh
go test -p 2 ./...
bash test-install.sh
bash release.sh v0.1.0
(cd dist && sha256sum -c checksums.txt) # use shasum -a 256 -c checksums.txt on macOS
python3 bench.py
```

The optional second argument to `release.sh` is a trusted public HTTPS origin.
The script builds locally, writes the raw executables, `SKILL.md`, and
`checksums.txt` to dist, and never publishes. It uses CGO_ENABLED=0, strips debug information
and builds for HTTP/1.1. For HTTP/2 endpoints use a normal Go build without
the `nethttpomithttp2` tag. Go's soft memory limit defaults to 16 MiB in
this CLI. Override it with GOMEMLIMIT. RSS also includes code and OS mappings.

| Release asset | Host requirement |
| --- | --- |
| acc-linux-amd64 | x86-64 Linux, static, system CA roots for HTTPS |
| acc-linux-arm64 | ARM64 Linux, static, system CA roots for HTTPS |
| acc-darwin-amd64 | Intel macOS, macOS system libraries |
| acc-darwin-arm64 | Apple Silicon, macOS system libraries |

`acc upgrade` reads the latest release from `github.com/litmers-dev/acc`,
downloads the matching binary, `SKILL.md`, and `checksums.txt`, then verifies
both SHA-256 digests before replacing the executable and installed skill. Set
`ACC_RELEASE_REPO` or `ACC_RELEASE_API` only when using a reviewed mirror.

`acc skill install --agent` accepts `all`, `orca`, `claude`, `codex`, `cursor`,
`opencode`, or `gemini`. Agent paths are detected from the user's home
directory. Existing edited skill files are never overwritten by installation.

The optional benchmark needs Python 3.9+, ps and capacity for 100 processes.
It uses loopback with synthetic credentials. Pass `--baseline /path/to/main.go`
to compare a single-file legacy client that lacks help and version commands.

## GitHub Actions

After extracting this directory as a repository, configure
`.github/workflows/acc-dogfood-example.yml` on a trusted ref. Set repository
variables ACC_LINUX_AMD64_URL and ACC_LINUX_AMD64_SHA256 plus
ACC_LINUX_ARM64_URL and ACC_LINUX_ARM64_SHA256 (independently reviewed
lowercase digests), ACC_API_URL, ACC_ORG_ID and ACC_PROJECT_ID, plus a
read-only ACC_TOKEN secret. Run manually or invoke the local reusable workflow
from the same repository with that secret.
The token is scoped to the list step. Do not accept release pins, URLs or
workflow code from untrusted pull requests.

The composite action needs Bash, curl, sha256sum or shasum, and Actions cache.
Cache entries are keyed by OS, architecture and digest. Every job verifies
a private copy before adding its directory to GITHUB_PATH. On checksum failure
evict the cache entry and verify the release independently. Subsequent steps
can call `acc` directly. For another repository, reference this action at a
reviewed full commit SHA and provide the matching runner URL and digest.

## Project policies

ACC CLI is distributed under the [MIT license](LICENSE). See
[contribution and testing instructions](CONTRIBUTING.md) and
[private vulnerability reporting](SECURITY.md).
