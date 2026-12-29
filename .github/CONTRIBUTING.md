# Contributing

Thanks for taking an interest. The bar is small, well-tested changes.

## The loop

The full development loop — build, run against a dev AInsel install with
`plugins.requireSignature: false`, watch the `Plugin` resource go Ready — is
documented in AInsel's
[author guide](https://github.com/ainsel-project/ainsel/blob/main/docs/writing-a-plugin.md#the-development-loop).
The [README](../README.md) explains what the plugin is and does.

## Checks before you open a pull

```bash
go test ./...   # the Go side: tools, wiring, hub client, chart-facing rules
cd ui && npm ci && npm test   # the console side: vitest
```

Both run in CI on every pull; a red check is an unreviewable change. Chart
render assertions live in `chart/tests/render_test.sh` and run under CI too.

## Conventions

- **Conventional Commits** (`feat:`, `fix:`, `chore:` …) — releases are cut by
  release-please straight from commit messages, so the message *is* the
  changelog.
- One logical change per commit; branch names like `fix/42-confirm-dialog`.
- Pull requests link the issue they close (`Closes #N`).
- No internal hostnames, logins, or private URLs in code, fixtures, or docs —
  this repo is public and so is its history.

## Tests

New behaviour gets a test in the place the behaviour lives: Go tests next to
the package, UI tests beside the component (`*.test.tsx`). UI tests use the
SDK stand-ins in `ui/src/testing/` and neutral fixture identities — never a
real person's login.
