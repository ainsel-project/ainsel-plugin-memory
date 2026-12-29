# Security Policy

## Reporting a vulnerability

Please report security issues **privately**, through GitHub's security
advisory system: [Security → Report a vulnerability][report] on this
repository. Do not open a public issue for anything a fix would expose.

[report]: https://github.com/ainsel-project/ainsel-plugin-memory/security/advisories/new

We aim to answer every report within a week. Fix, disclose, credit — in that
order, in public, once a patch is out.

## What counts as in scope

This plugin sits between an AInsel hub and a mem0 server, and holds or can
reach more than it looks like:

- **Credential paths.** The mem0 admin token (`$MEM0_API_KEY`, rendered only
  as a `secretKeyRef`), the chart-generated dreaming key that seals provider
  API keys, and the hub-minted caller credentials. Anything that leaks,
  logs, or confuses one of these is a security issue even if it "only"
  requires cluster access to exploit.
- **Memory isolation.** Each agent's memory is scoped by the AInsel resource
  id taken from the caller's credential, never from an argument. Any way to
  read, write, or delete another agent's memories — through the MCP tools,
  the console routes, or the chart — is a security issue.
- **The dreamer bounds.** Forgetting is capped, recently-recalled memories
  are protected, and every change keeps its before-text. Defeating either
  bound is a security issue.
- **Setup writes.** The Setup wizard and its re-apply loop write images,
  skill grants and triggers on the plugin's behalf, gated on the hub's admin
  and group-access checks. Bypassing that gate is a security issue.

## Hardening expectations

Runs are nonroot with a read-only-ish surface by chart default; releases are
signed keyless (GitHub OIDC) and AInsel pins plugins by digest. A change that
weakens either is treated as a security issue, not a preference.
