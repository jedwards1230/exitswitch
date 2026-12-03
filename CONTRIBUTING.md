# Contributing to exitswitch

exitswitch is a small Go service that hot-swaps the exit location of a gluetun VPN
container through gluetun's HTTP control API, shipped as a multi-arch container image.
All changes go through the workflow below.

## Prerequisites

- Go at the version in `go.mod` (CI installs it from `go.mod`)
- [golangci-lint](https://golangci-lint.run/) v2 (CI pins v2.14.0). To run exactly the
  CI version without installing it:
  `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run ./...`
- Docker with BuildKit, i.e. the `buildx` plugin, to build the image. The legacy builder
  cannot build this Dockerfile: it uses cache mounts and `$BUILDPLATFORM`.
- [pre-commit](https://pre-commit.com/)

Tests need neither a gluetun instance nor network access: they run against an
`httptest` fake of gluetun's control server.

## Build, test & lint

The commands CI runs, by job (`.github/workflows/ci.yml`):

```bash
# Test
go mod verify
go test -race -coverprofile=coverage.out -covermode=atomic ./...

# Lint
go vet ./...
golangci-lint run ./...   # also fails on any file gofmt would change
go mod tidy && git diff --exit-code go.mod go.sum
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./cmd/exitswitch

# pre-commit
pre-commit run --all-files --show-diff-on-failure

# Docker build: CI builds linux/amd64 and linux/arm64 without pushing, then loads
# linux/amd64 and runs the smoke step against it
docker buildx build --platform linux/amd64,linux/arm64 --build-arg VERSION=dev .
docker buildx build --load --platform linux/amd64 --build-arg VERSION=dev -t exitswitch:ci .
```

The Docker job's smoke step checks that the image's user is `65532:65532`, that
`--version` prints the version stamped in with `-ldflags -X main.version`, and, with
the container running read-only with no capabilities and no gluetun, that `/healthz`
answers and `/readyz` does not report ready.

Go code is formatted with gofmt. The `formatters` section of `.golangci.yml` enables it,
so `golangci-lint run`, and with it the Lint job, fails on a file gofmt would change;
`golangci-lint fmt` rewrites such files in place.

What each test layer proves, and how to verify a change by hand, is in
[docs/TESTING.md](docs/TESTING.md).

## Documentation

Keep documentation current as part of the change, not as a follow-up — update the README
and any affected docs in the same PR. In particular:

- a new or changed config key, flag, environment variable, endpoint, response field,
  status code or metric → [docs/CONTRACT.md](docs/CONTRACT.md), the README, and
  [`examples/config.yaml`](examples/config.yaml) as it applies;
- a change to how a package works → its package doc comment, in the same PR.

## Before you open a PR

- Make sure all CI checks pass locally first — run the formatter (`golangci-lint fmt`),
  the linter, and the tests.
- Run `pre-commit run --all-files` (this repo uses pre-commit hooks).

## Branching & commits

- Branch off `main`; never commit directly to `main`.
- Use [Conventional Commits](https://www.conventionalcommits.org/) prefixes (`feat:`, `fix:`, `docs:`, `chore:`, `refactor:`, `test:`, …).
- Sign your commits where possible (`git commit -S`).
- Keep each PR focused; delete dead code rather than commenting it out.

## Pull requests

- Open the PR against `main`, as a draft while you iterate.
- Every PR runs CI; the final `CI` job passes only when every other job did, and is the
  check to wait for.
- An automated code review runs on each PR; address and resolve its threads like any
  other review. It skips draft PRs, so mark the PR ready for review once CI is green. A
  review with blocking findings files a "changes requested" review; push the fixes and
  resolve the threads, and the next clean review dismisses it.
- Resolve **all** review threads before the PR is merged.
- A PR can be merged once CI is green and all review threads are resolved.

## Releases

Releases are opt-in. Before merging, add one of `semver:patch`, `semver:minor`, or
`semver:major` to the PR to cut a release on merge; with no label (or `semver:none`),
merging does not release. If the workflow cannot read the merged PR's labels, the run
fails and releases nothing: re-run it.

Merging a labelled PR to `main` runs
[`.github/workflows/release.yml`](.github/workflows/release.yml), which tags `vX.Y.Z`
with AI-generated notes, builds the image from the tag for `linux/amd64` and
`linux/arm64`, pushes it to `ghcr.io/jedwards1230/exitswitch` as `X.Y.Z` and `latest`,
and publishes the GitHub Release. The git tag is the only source of the version; it is
stamped into the binary at build time.

A maintainer can also run the workflow by hand (`workflow_dispatch`) with a bump type, or
as a dry run that previews the version and notes without publishing. A real run must be
dispatched from `main`; a dry run may come from any branch, e.g. to preview a change to
`release.yml`. Before the first `vX.Y.Z` tag, a real dispatch with bump type `patch`
fails instead of cutting v0.0.1: choose `minor` for v0.1.0, or `major`.
