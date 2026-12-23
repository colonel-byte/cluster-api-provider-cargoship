# Renovate

Source: [`renovate.yaml`](https://github.com/colonel-byte/cluster-api-provider-cargoship/blob/main/.github/workflows/renovate.yaml). Runs hourly on a cron, on a manual dispatch with a log level and a dry-run toggle, and when the Renovate config itself lands on `main`.

This repository runs Renovate self-hosted rather than through the hosted app: the job mints an installation token from the same GitHub App release-please uses and runs `renovatebot/github-action` against this repository only, reading [`renovate.json5`](https://github.com/colonel-byte/cluster-api-provider-cargoship/blob/main/.github/renovate.json5). The cron is the whole schedule - Renovate only looks at the repository when the workflow fires.

Go pseudo-versions are left alone: `digest` updates are disabled for `gomod`, because each one is a jump to an arbitrary upstream commit with no release behind it. `go mod tidy` still raises a pseudo-version when another module requires a newer one, and a tagged release is still offered.

Three things in the workflow are load-bearing:

- The **package cache** under `/tmp/renovate/cache` is what makes an hourly cadence affordable; an uncached run re-resolves every module in the vendored tree. The repository cache stays disabled, because restoring stale pull request state makes Renovate abort with "Repository has changed during renovation".
- `RENOVATE_ALLOWED_COMMANDS` is the global half of the config's `postUpgradeTasks`: Renovate refuses to read allowed commands from a repository file, so the `go tool mage generate:osvOverrides` the tasks run (the target behind `make vendor-osv`, called directly because make's bash dies on the Renovate container's `/etc/bash.bashrc` under `-u`) must be allowlisted here, wrapped in the same `command -v go` guard the config uses - Renovate only installs `go` on a branch `gomod` updates, and an unguarded task fails every other branch with `spawn go ENOENT`. A command that stops matching is skipped with a log warning, and the failure mode is a red pull request, not an error.
- Pull requests are authored by the app's own bot, not `renovate[bot]`, which is why the workflows that special-case bot authors ([commitlint](commitlint.md), [fix-vendor-osv](fix-vendor-osv.md)) match the `[bot]` suffix rather than a name.
