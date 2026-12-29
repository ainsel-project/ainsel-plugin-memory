## What

<!-- One paragraph: what changes, and why. Link the issue (Closes #N). -->

Closes #

## Verification

- [ ] `go test ./...` passes
- [ ] `cd ui && npm ci && npm test` passes (UI changes)
- [ ] Chart renders (`helm template`) when chart/ touched
- [ ] No internal hostnames, personal logins, or private URLs introduced
- [ ] Docs (README / docs/) updated where behaviour they describe changed

## Notes for the reviewer

<!-- Anything that saves them time: what to look at first, known gaps. -->
