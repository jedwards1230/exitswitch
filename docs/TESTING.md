# Testing exitswitch

All tests are hermetic: gluetun is replaced by an in-process fake
(`internal/gluetun/gluetuntest`), every listener binds to `127.0.0.1`, and
timings are shortened (a 2 s swap timeout, 5 ms polling), so the whole suite
runs in a few seconds and needs no network, VPN or container runtime.

## Running the gates

With a local Go toolchain (the version in `go.mod`):

```bash
go vet ./...
go test -race ./...
gofmt -l .            # must print nothing
go mod tidy && git diff --exit-code go.mod go.sum
golangci-lint run ./...
```

Without a local toolchain, run the same commands in the official images. Mount
a module and build cache so repeated runs are fast, and run as your own user so
nothing in the tree ends up root-owned:

```bash
docker run --rm -u "$(id -u):$(id -g)" -v "$PWD":/src -w /src \
  -v exitswitch-gomod:/tmp/gomod -v exitswitch-gocache:/tmp/gocache \
  -e GOMODCACHE=/tmp/gomod -e GOCACHE=/tmp/gocache -e HOME=/tmp \
  golang:1.26.11 sh -c 'go vet ./... && go test -race ./... && gofmt -l .'

docker run --rm -u "$(id -u):$(id -g)" -v "$PWD":/app -w /app \
  -v exitswitch-gomod:/tmp/gomod -v exitswitch-gocache:/tmp/gocache \
  -e GOMODCACHE=/tmp/gomod -e GOCACHE=/tmp/gocache -e HOME=/tmp \
  -e GOLANGCI_LINT_CACHE=/tmp/gocache/lint \
  golangci/golangci-lint:v2.14.0 golangci-lint run ./...
```

The non-alpine `golang` image ships gcc, which `-race` needs. The named volumes
must be writable by your uid; on a fresh machine create them once with
`docker run --rm -v exitswitch-gomod:/a -v exitswitch-gocache:/b busybox chown -R "$(id -u):$(id -g)" /a /b`.

Cross-compile check for both release architectures:

```bash
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o /dev/null ./cmd/exitswitch
done
```

Run one test with `go test -race -run 'TestSwapHappyPath' ./internal/app`.

## The fake gluetun

`gluetuntest.Fake` is an `httptest.Server` that mimics gluetun v3.41's control
server closely enough to exercise every code path:

- routes on the raw request URI like gluetun, so a stray query string or
  trailing slash fails the request;
- enforces `X-API-Key` when `State.APIKey` is set;
- applies `PUT /v1/vpn/settings` as a patch (absent lists keep, arrays
  replace), answers `settings left unchanged` for an identical selection, and
  otherwise brings up a new public IP;
- records every request (`Requests`, `Puts`) and signals `PutStarted` when a
  PUT arrives;
- can fail or stall on demand: `PutStatus`/`PutBody`, `PutBlock`, `Down`,
  `SettingsGetStatus`, `NeverUp`, `EmptyPolls`, `StalePolls`, `SameIP`,
  `ExitCountry`, `Provider: "custom"`.

Its `GET /v1/vpn/settings` response includes a fake WireGuard private key, so
tests can assert that the settings body never reaches the logs.

## What each test file covers

### `cmd/exitswitch/main_test.go`

- `TestRunFlags`: `--version` output and exit code, unknown flags and positional
  arguments exit 2, `--config` and `EXITSWITCH_CONFIG` precedence.

### `internal/config/config_test.go`

- `TestParseValid`, `TestParseDefaultsGluetunURL`: normalization (trimming,
  label defaults to the id, gluetun URL default and trailing-slash trim).
- `TestParseInvalid`: every validation rule in CONTRACT.md §2, one case each,
  including the refusal of an unauthenticated non-loopback `listen`.
- `TestIsLoopback`: which listen addresses count as loopback.
- `TestLocationMatches`: case-insensitive set equality used by the startup
  restore (absent and empty city lists are equal).
- `TestAllowed`, `TestRestartRequiredChanges`, `TestLoadFile`.
- `TestExampleConfigIsValid`: `examples/config.yaml` stays loadable.

### `internal/gluetun/client_test.go`

- `TestSelectionBody`: the exact PUT body, with `"cities":[]` when a location
  has no cities.
- `TestAPIKeyHeader`: `X-API-Key` sent only when configured; exact paths with
  no query string even when the base URL ends in `/`.
- `TestSetSelectionErrors`, `TestSetSelectionTimeout`: non-2xx text surfaced,
  truncated and folded to one line; the PUT timeout.
- `TestSelectionReadsOnlyTheServerSelection`, `TestSelectionErrorHidesBody`:
  the minimal decode of `GET /v1/vpn/settings` and no echo of its error body.
- `TestGetErrors`: undecodable and unreachable responses.

### `internal/state/state_test.go`

- `TestSaveLoadRoundTrip`: atomic write leaves exactly `{"id":"..."}` and no
  temporary files.
- `TestLoad`, `TestSaveFailsWithoutDirectory`.

### `internal/app/swap_test.go`

- `TestSwapHappyPath`: exact PUT body and `X-API-Key` header, state file
  written, status and metrics updated.
- `TestSwapWaitsForTheNewTunnel`: a stale pre-swap IP is not taken as success;
  the same IP after the tunnel went down is.
- `TestSwapGluetunError`: a 400 from gluetun gives 502, no state written,
  `gluetun_error` counted.
- `TestSwapTimeout`, `TestSwapRefusedForCustomProvider`,
  `TestSwapSettingsLeftUnchanged`, `TestSwapExitCountryMismatch`.
- `TestConcurrentSwapConflict`: a second swap during a blocked PUT gets 409
  (API) and a visible 409 page (form).
- `TestUnknownIDRejected`: unknown or crafted ids give 404 and nothing is sent
  to gluetun.
- `TestFormSwapRedirects`: `POST /select` answers 303 and swaps in the
  background.

### `internal/app/http_test.go`

- `TestAuthIdentityHeader`: missing, empty, repeated and disallowed identities
  get 403; allow-list matching is case-insensitive.
- `TestNoIdentityHeaderOnLoopback`.
- `TestCrossSiteRequestsRejected`: `Sec-Fetch-Site` and `Origin` checks on both
  state-changing routes.
- `TestPutLocationRequestValidation`: 415 for a wrong content type; 400 for
  malformed, unknown-field, trailing, missing-id and oversized bodies.
- `TestRoutingAndMethods`: 404/405, and no ops routes on the control listener.
- `TestIndexPage`, `TestIndexPageEscapesIdentity`: page content, no JavaScript,
  security headers, the CSP nonce, HTML escaping.
- `TestStatusAndLocationsJSON`: the exact JSON shapes.

### `internal/app/reload_test.go`

- `TestHotReloadValid`: new locations, default and allow list apply without a
  restart.
- `TestHotReloadInvalidKeepsOldConfig`: five kinds of bad file keep the old
  config and count one failure per distinct content.
- `TestHotReloadMissingFile`.
- `TestHotReloadRestartRequiredFieldsNotApplied`: each restart-only field is
  logged and kept.
- `TestHotReloadConfigMapSymlinkSwap`: a Kubernetes-style `..data` symlink swap
  is detected by content hash.

### `internal/app/restore_test.go`

- `TestStateRestoreOnStartup`: persisted id applied; unknown or malformed state
  falls back to `default`; an already-matching selection sends no PUT; an
  unreadable settings route still applies; the custom provider is never
  switched; the settings body never reaches the logs.
- `TestRestoreWaitsForGluetunAndBlocksSwaps`: backoff while gluetun is down,
  409 for user swaps and 503 readiness until it is up.

### `internal/app/run_test.go`

- `TestOpsEndpoints`: `/healthz`, `/readyz` following the probe, `/metrics`
  names, no control API on the ops listener.
- `TestRunHealthzBeforeGluetun`: the full `Run` against an unreachable gluetun
  serves healthz, keeps readyz at 503 and shuts down on context cancel.
- `TestRunRefusesUnauthenticatedNonLoopbackListen`.
