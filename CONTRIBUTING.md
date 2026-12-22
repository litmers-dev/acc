# Contributing to ACC CLI

Use the project issue tracker for reproducible non-sensitive bugs and proposals.
Include the CLI and Go versions, OS, expected behavior and a minimal example.
Follow [SECURITY.md](SECURITY.md) for suspected vulnerabilities.

Use Go 1.24 or newer with a C compiler for race testing. From the CLI module root run

```sh
go fmt ./...
go vet ./...
go test -race -cover ./...
go build -trimpath -o acc .
./acc --version
```

Keep changes scoped. Use Go conventions, return actionable errors, and keep
tokens out of arguments, logs, fixtures and screenshots. Use local HTTP test
servers and temporary directories. Add automated regression tests for fixes
and success and failure cases for new behavior. Update usage and compatibility
notes when a flag, exit status or output format changes.

Submit a pull request explaining the issue, alternatives, user impact and test
results. Maintainers should review permission changes, redirects, credential
handling and filesystem writes before merge. Resolve vet warnings and failed
checks before release. Contributions must be available under the project's
[MIT license](LICENSE) and you must have permission to submit them.

Use a current patched Go toolchain for release review. The module recommends
Go 1.27.5 or newer. Check the selected version with `go version`, especially
when automatic toolchain selection is disabled. To reproduce the CI scan
with access to the public Go vulnerability database, run

```sh
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```
