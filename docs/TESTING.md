# Testing exitswitch

All tests are hermetic: gluetun is replaced by an in-process fake
(`internal/gluetun/gluetuntest`), every listener binds to `127.0.0.1`, and
timings are shortened (a 2 s swap timeout, 5 ms polling), so the whole suite
runs in a few seconds and needs no network, VPN or container runtime.

## Running the tests

The gates CI runs (tests, vet, lint, tidy, cross-compile, image build) and the exact
commands are in [CONTRIBUTING.md](../CONTRIBUTING.md). For the tests alone:

```bash
go test -race ./...
```

Any Go 1.26 toolchain works. `-race` needs cgo and a C compiler on the host.

Run one test with `go test -race -run 'TestSwapHappyPath' ./internal/app`.

## Verifying by hand

Without gluetun, the binary still starts and serves everything that does not need
it. With the example config (the state file path need not exist; a missing state
file falls back to `default`):

```bash
go run ./cmd/exitswitch --config examples/config.yaml &
curl -s localhost:9090/healthz                       # ok
curl -s -o /dev/null -w '%{http_code}\n' localhost:9090/readyz   # 503: no gluetun
curl -s localhost:8080/api/v1/locations              # 403: no identity header
curl -s -H 'Tailscale-User-Login: alice' localhost:8080/api/v1/locations
curl -s -H 'Tailscale-User-Login: alice' localhost:8080/api/v1/status   # gluetunError set
```

A swap needs a real gluetun with a VPN account; until its control server answers,
`PUT /api/v1/location` returns 503 (`starting up`, with `Retry-After`) because the
startup restore is still waiting.

## The fake gluetun

`gluetuntest.Fake` is an `httptest.Server` that mimics gluetun v3.41's control
server closely enough to exercise every code path:

- routes on the raw request URI like gluetun, so a stray query string or
  trailing slash fails the request;
- enforces `X-API-Key` when `State.APIKey` is set;
- applies `PUT /v1/vpn/settings` as a patch (absent lists keep, arrays
  replace) to countries, cities, hostnames and names, answers `settings left
  unchanged` for an identical selection, and otherwise brings up a new public
  IP;
- reports a VPN type (`VPN`, default `wireguard`) and `*_only` toggles
  (`Only`) in `GET /v1/vpn/settings`, for server filtering;
- records every request (`Requests`, `Puts`) and signals `PutStarted` when a
  PUT arrives;
- can fail or stall on demand: `PutStatus`/`PutBody`, `PutBlock` (stall before
  applying), `PutHang` (apply, then never answer: a lost response), `Down`,
  `SettingsGetStatus`, `NeverUp`, `EmptyPolls`, `StalePolls`, `StartingPolls`
  (status stays `starting` while the new IP is already set), `SameIP`,
  `ExitCountry`, `ExitCountries` (scripted exit country per connection),
  `Provider: "custom"`, and the unmanaged filters `Regions`, `Hostnames`, `Names`;
- implements `PUT /v1/vpn/status` with gluetun's `ApplyStatus` rules (`stopped`
  only from running and clearing the public IP, `running` only from stopped or
  completed and picking a new connection, otherwise `already <status>`), records
  it (`StatusPuts`, `StatusPutStarted`), and can block (`StatusPutBlock`) or
  fail (`StatusPutStatus`) it.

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
- `TestMismatchRetries`: `swap.mismatchRetries` default, range and type checks.
- `TestExclusions`, `TestServersFile`: `swap.exclude` defaults (all `true`),
  overrides and unknown kinds; `gluetun.serversFile` default and trimming.
- `TestAllowed`: ASCII-only case-insensitive allow-list matching (a Kelvin-sign
  lookalike does not match).
- `TestHostIsLoopback`: which `Host` values count as loopback for the
  DNS-rebinding guard.
- `TestRestartRequiredChanges`, `TestLoadFile`.
- `TestExampleConfigIsValid`: `examples/config.yaml` stays loadable.

### `internal/gluetun/client_test.go`

- `TestSelectionBody`: the exact PUT body, with `"cities":[]` when a location
  has no cities, `hostnames` and `names` only when managed and as `[]` when
  not needed or for a fallback.
- `TestAPIKeyHeader`: `X-API-Key` sent only when configured; exact paths with
  no query string even when the base URL ends in `/`.
- `TestSetSelectionErrors`, `TestSetSelectionTimeout`: non-2xx text surfaced,
  truncated and folded to one line; the PUT timeout.
- `TestSelectionReadsOnlyTheServerSelection`, `TestSelectionErrorHidesBody`:
  the minimal decode of `GET /v1/vpn/settings` and no echo of its error body.
- `TestSetVPNStatus`: the status PUT body, `{"outcome"}` decoding and errors.
- `TestForeignFilters`: which unmanaged server filters block a swap, and that
  hostnames and names do not when exitswitch manages them.
- `TestClientIgnoresEnvironmentProxy`: the transport never uses an env proxy.
- `TestGetErrors`: undecodable and unreachable responses.

### `internal/gluetun/serverlist/serverlist_test.go`

Uses the synthetic `testdata/servers.json` (never a real provider list).

- `TestLoad`: only the provider's entry is decoded (key matched
  case-insensitively), flags absent from the file are false.
- `TestLoadErrors`: missing file, directory, unknown provider, non-object,
  truncated and malformed JSON.
- `TestSelect`: the filter table: default exclusions, configurable
  exclusions, VPN type, case-insensitive countries and cities, de-duplication,
  gluetun's `*_only` toggles, names added when a Secure Core entry shares a
  hostname (and a hostname withdrawn when an excluded server matches both), and
  the empty results that trigger a fallback. Every case also replays gluetun's
  filter over the result and fails if an excluded server could be picked.

### `internal/metrics/metrics_test.go`

- `TestSetCurrentLocation`: the gauge keeps the current location after a
  reload removes it and deletes stale series without a full reset.

### `internal/state/state_test.go`

- `TestSaveLoadRoundTrip`: atomic write leaves exactly `{"id":"..."}` and no
  temporary files.
- `TestLoad`, `TestSaveFailsWithoutDirectory`.

### `internal/app/swap_test.go`

- `TestSwapHappyPath`: exact PUT body and `X-API-Key` header, state file
  written, status and metrics updated.
- `TestSwapWaitsForTheNewTunnel`: a stale pre-swap IP, or a new IP while status
  is still `starting`, is not taken as success; the same IP after the tunnel
  went down is.
- `TestSwapGluetunError`: a 400 from gluetun gives 502, no state written,
  `gluetun_error` counted.
- `TestSwapRefusedForIncompatibleGluetunSettings`: the custom provider and
  unmanaged regions/hostnames/names filters give 502 `refused` with no PUT.
- `TestSwapLostGluetunResponse`: a PUT whose response is lost counts as
  accepted only if gluetun's re-read selection matches.
- `TestShutdownDuringSwap`: `Close` during a blocked PUT gives the caller 503,
  counts `canceled`, writes no state, and later swaps get 503.
- `TestStateWriteFailure`: an unwritable state file does not fail the swap; it
  is counted and shown as `stateError`.
- `TestSwapTimeout`, `TestSwapSettingsLeftUnchanged`, `TestSwapExitCountryMismatch`.
- `TestConcurrentSwapConflict`: a second swap during a blocked PUT gets 409
  (API) and a visible 409 page (form) whose refresh targets `/`.
- `TestUnknownIDRejected`: unknown or crafted ids give 404 and nothing is sent
  to gluetun.
- `TestFormSwapRedirects`: `POST /select` answers 303 and swaps in the
  background.

### `internal/app/serverfilter_test.go`

Server filtering (CONTRACT.md §2.2), against an inline synthetic server list:

- `TestSwapSendsAllowedHostnames`: the PUT carries the location's hostnames
  (and names when a Secure Core entry shares a hostname) without Tor, Secure
  Core and free servers; cities, configurable exclusions, the VPN type and
  gluetun's `*_only` toggles narrow it; hostnames and names exitswitch set
  earlier are replaced, not refused.
- `TestSwapServerFilterFallback`: a missing, unparsable or provider-less list,
  a location with no allowed server, and unreadable gluetun settings each send
  `"hostnames":[]` and `"names":[]`, still succeed, and show up in `serverFilterError`, on the
  page and in `exitswitch_server_filter_fallbacks_total{reason}`.
- `TestServerFilterErrorClearsAfterAFilteredSwap`.
- `TestSwapRefusedForForeignFiltersWithServerFilter`: regions (and the
  custom provider) are still refused with managed hostnames and names.
- `TestSwapLostResponseWithServerFilter`: the lost-response re-read compares
  hostnames and names too.
- `TestRestoreReappliesServerFilter`: the restore reapplies the right location
  when gluetun's hostnames or names are not the allowed lists, skips it when
  they are, and
  reports a fallback when the list is missing.

### `internal/app/retry_test.go`

Exit-country mismatch reconnects (CONTRACT.md §7.3):

- `TestMismatchRetryThenMatch`: one reconnect (stop then start, no settings
  re-sent) lands in the right country; counter 1, no warning.
- `TestMismatchRetriesExhausted`: two reconnects, then the warning and
  `exitCountryMismatch`; the result stays `success`.
- `TestMismatchRetriesDisabled`: `mismatchRetries: 0` sends no status PUT.
- `TestMismatchRetryFailureEndsSwap`: a failed reconnect ends the swap as
  `gluetun_error` and keeps the persisted state.
- `TestConcurrentSwapDuringMismatchRetry`: the status `retry` object and the page
  message during a reconnect, and 409 for a concurrent swap.
- `TestMismatchRetriesHotReload`: reloaded values apply to the next swap.
- `TestShutdownDuringMismatchRetry`: `Close` mid-reconnect gives 503 `canceled`.

### `internal/app/http_test.go`

- `TestAuthIdentityHeader`: missing, empty, repeated and disallowed identities
  get 403; allow-list matching is case-insensitive.
- `TestNoIdentityHeaderOnLoopback`: without an identity header, loopback `Host`
  values pass and rebinding hosts get 403 (and never reach gluetun).
- `TestFormSelectErrorPages`: `POST /select` failures (404, 400, 503 starting
  up, 503 shutting down) re-render the page with a visible message.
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
  503 `starting up` (with `Retry-After`) for user swaps without a swap shown in
  progress, and 503 readiness until it is up.

### `internal/app/run_test.go`

- `TestOpsEndpoints`: `/healthz`, `/readyz` following the probe, `/metrics`
  names, no control API on the ops listener.
- `TestRunHealthzBeforeGluetun`: the full `Run` against an unreachable gluetun
  serves healthz, keeps readyz at 503 and shuts down on context cancel.
- `TestRunRefusesUnauthenticatedNonLoopbackListen`.
