---
name: acc
description: Check ACC login configuration and inspect authorized usage with the acc CLI.
---

# ACC

Use `acc version`, `acc auth status` and `acc usage` only for the user's
requested work. Status shows local configuration. Usage requires read access
and may require ACC_ORG_ID. Summarize only requested, non-sensitive fields.

If login is missing or rejected, ask the user to run `acc onboarding --agent`
with their agent name (claude, codex or gemini) in their own terminal.
The user handles provider verification, organization choice and approval.
Never read the credential file, inspect secrets, request passwords or codes,
relay login links, or include credentials in arguments, logs or responses.

Use `acc --help` for other commands. Device onboarding requests usage.read
only. Check authorization separately for sandboxes and services. Obtain
explicit approval before mutations, charges or access changes. Stop on denied
access and leave any step-up verification to the user.
