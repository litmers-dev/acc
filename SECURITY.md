# Reporting a security issue

Please report privately. On the published GitHub repository use **Security →
Report a vulnerability**. If the button is unavailable, contact a maintainer
privately through the repository owner's verified contact and ask for a secure
channel before sending details. Never open a public issue containing exploit
details, access tokens, customer data or unredacted command output.

Include the affected version or commit, platform, impact, prerequisites and
minimal reproduction using synthetic data. Test only in environments you own.
Revoke any exposed credentials immediately.

## Maintainer procedure

Triage reports against the latest stable release and the development branch.
Aim to acknowledge within three business days and provide a status update
within seven. Record impact, affected versions, owner and mitigation in the
private advisory. Escalate active exposure immediately. Review the fix privately,
add a regression test and rerun CLI checks. Coordinate release and disclosure
with the reporter. Publish affected and fixed versions, upgrade instructions,
workarounds and advisory identifiers when available. Request a CVE where
appropriate. Older releases should upgrade to the latest fixed version.

## Threat model and release review

- A malicious API endpoint could receive a bearer token. Review the origin
  before supplying credentials, including overrides from CI and shell settings.
  Use HTTPS and reserve loopback HTTP for isolated tests with synthetic data.
  Never allow an untrusted pull request to set the endpoint for a privileged job.
- Local users and CI logs can expose account data. Keep the credential file
  private, scope tokens to the job and restrict access to successful output.
  A compromised runner or account can read its own secrets. Rotate credentials
  after suspected exposure and replace compromised runners.
- A compromised download or cache can substitute a binary. Obtain SHA-256
  pins through an independently trusted channel. The installer checks cached
  and downloaded bytes. A digest supplied by the same compromised publisher
  cannot establish provenance.

Run the scheduled Go vulnerability check again before release. Review changes
to the toolchain, scanner and pinned CI actions. Record affected symbols, Go
versions, fixes and retest results in the release review. Block publication
on a failed scan. Rebuild affected binaries with a patched toolchain and
recompute checksums before distributing a fix.
