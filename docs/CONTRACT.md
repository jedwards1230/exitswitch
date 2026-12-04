# exitswitch service contract

This is the authoritative description of exitswitch's configuration, HTTP surface,
gluetun interaction and metrics. Every rule below is enforced by a test, named in
the right-hand column or inline. Test names refer to functions under `internal/`
and `cmd/` (`go test -run <Name> ./...`).

## 1. Command line and environment

| Input | Meaning | Default |
|---|---|---|
| `--config <path>` | YAML config file. The flag wins over the env var. | `$EXITSWITCH_CONFIG`, else `/etc/exitswitch/config.yaml` |
| `--version` | Print the build version (`-ldflags "-X main.version=..."`, `dev` otherwise) and exit 0. | |
| `EXITSWITCH_CONFIG` | Config path when `--config` is not given. | |
| `EXITSWITCH_GLUETUN_APIKEY` | gluetun control-server API key. When set, sent as `X-API-Key` on every gluetun request. | unset: no key sent |

Exit codes: `0` clean shutdown (SIGTERM/SIGINT) or `--version`, `1` startup or
runtime error (invalid config, listener failure), `2` bad flags or positional
arguments. Enforced by `TestRunFlags`.

Logs are JSON (`log/slog`) on stderr. The API key and the body of gluetun's
`GET /v1/vpn/settings` (which contains VPN credentials) are never logged
(`TestStateRestoreOnStartup` asserts the fake's secret never reaches the logs).

## 2. Configuration file

```yaml
listen: "127.0.0.1:8080"          # UI + JSON API
opsListen: "0.0.0.0:9090"         # /healthz, /readyz, /metrics only; empty = off
gluetun:
  url: "http://127.0.0.1:8000"
  serversFile: "/gluetun/servers.json"         # empty = no server filtering
stateFile: "/var/lib/exitswitch/state.json"   # empty = no persistence
auth:
  identityHeader: "Tailscale-User-Login"
  allow: []
swap:
  mismatchRetries: 2              # reconnects when the exit country is wrong
  exclude:                        # server kinds kept out (needs gluetun.serversFile)
    tor: true
    secureCore: true
    free: true
default: nl
locations:
  - id: nl
    label: Netherlands
    countries: ["Netherlands"]
    cities: []
```

A complete example is [`examples/config.yaml`](../examples/config.yaml)
(`TestExampleConfigIsValid` keeps it valid).

| Field | Type | Rules | Reload |
|---|---|---|---|
| `listen` | `host:port` | Required. If `auth.identityHeader` is empty, the host must be loopback (`127.0.0.0/8`, `::1` or `localhost`); an empty host (`:8080`), `0.0.0.0`, `::` or any other address is refused and exitswitch does not start. | restart |
| `opsListen` | `host:port` | Optional; empty disables the ops listener. Must differ from `listen`. | restart |
| `gluetun.url` | URL | `http` or `https`, with a host; no credentials, query or fragment. A trailing `/` is trimmed; a path prefix is kept. Default `http://127.0.0.1:8000`. | restart |
| `gluetun.serversFile` | path | Optional; empty (the default) disables server filtering (§2.2). gluetun's server list, normally `/gluetun/servers.json` in gluetun's data directory, mounted read-only into exitswitch. Not checked at startup: it is read on every swap and restore, and a missing or unreadable file only falls back (§2.2). | restart |
| `stateFile` | path | Optional; empty disables persistence. Its directory must exist and be writable; this is not checked at startup, and a failed write is logged without failing the swap (§7.2). | restart |
| `auth.identityHeader` | header name | Optional; `[A-Za-z0-9][A-Za-z0-9-]*`. | restart |
| `auth.allow` | list of strings | Optional; entries must be non-empty. Matched case-insensitively. | hot |
| `swap.mismatchRetries` | integer | Optional, default `2`, between `0` and `10`. How many times a swap reconnects gluetun when the exit country is not one of the location's countries (§7.3); `0` only warns. Read at the start of each swap. | hot |
| `swap.exclude.tor` | boolean | Optional, default `true`. Keep Tor servers out of every swap (§2.2). Only with `gluetun.serversFile`. Read at the start of each swap. | hot |
| `swap.exclude.secureCore` | boolean | Optional, default `true`. Keep Secure Core (double-hop) servers out. | hot |
| `swap.exclude.free` | boolean | Optional, default `true`. Keep free-tier servers out. | hot |
| `default` | location id | Required; must be one of `locations[].id`. | hot |
| `locations` | list | At least one entry. | hot |
| `locations[].id` | string | `^[a-z0-9][a-z0-9-]{0,31}$`, unique. | hot |
| `locations[].label` | string | Optional; defaults to the id. | hot |
| `locations[].countries` | list of strings | At least one non-empty entry. Sent verbatim to gluetun. | hot |
| `locations[].cities` | list of strings | Optional; entries must be non-empty. Sent verbatim to gluetun. | hot |

Strings are trimmed. Unknown keys are an error (the decoder runs with
`KnownFields`), so a typo cannot silently disable a setting. The file may be at
most 1 MiB and must be a regular file (symlinks are followed).

Validation is enforced by `TestParseValid`, `TestParseDefaultsGluetunURL`,
`TestParseInvalid`, `TestMismatchRetries`, `TestExclusions`, `TestServersFile`,
`TestIsLoopback`, `TestLoadFile` and
`TestRunRefusesUnauthenticatedNonLoopbackListen`.

Country and city strings are the VPN provider's own names as gluetun knows them.
A name gluetun does not know makes the swap fail with gluetun's 400 text, which
lists the valid choices.

### 2.1 gluetun settings exitswitch does not own

exitswitch only ever sets `server_selection.countries` and
`server_selection.cities`, plus `server_selection.hostnames` and
`server_selection.names` when `gluetun.serversFile` is set (§2.2). gluetun ANDs every non-empty server filter, so the
operator must **not** set any other server filter in gluetun when using exitswitch:
`SERVER_REGIONS`, `SERVER_HOSTNAMES`, `SERVER_NAMES`, `SERVER_NUMBER`, or a fixed
endpoint IP (`OPENVPN_ENDPOINT_IP` / `WIREGUARD_ENDPOINT_IP`). A stale filter ANDed with a
new country matches no server; gluetun then reports `crashed` and keeps retrying,
and the swap ends with `timeout`. Policy filters such as ISPs, categories and the
`*_ONLY` toggles are left untouched; make sure every configured location has
servers that satisfy them.

When exitswitch can read gluetun's settings (§7), it enforces this: it refuses
to swap (result `refused`, HTTP 502) when gluetun reports a non-empty
`regions`, `hostnames`, `names` or `numbers` filter, naming the offending
filters in the error. With `gluetun.serversFile` set, exitswitch owns
`hostnames` and `names` (every swap rewrites both), so they are not refused but
replaced; `regions` and `numbers` still are. It also refuses when
gluetun reports `provider.name: custom`, which has no server list. Enforced by
`TestSwapRefusedForIncompatibleGluetunSettings`,
`TestSwapRefusedForForeignFiltersWithServerFilter` and `TestForeignFilters`.

### 2.2 Excluding Tor, Secure Core and free servers

gluetun picks a random server among those matching the selection, and its
special-server filters (`TOR_ONLY`, `SECURE_CORE_ONLY`, `FREE_ONLY`, ...) only
ever narrow a selection *to* those servers; none excludes them
(gluetun v3.41.3 `internal/provider/utils/filtering.go`). A plain country
selection can therefore land on a Tor server (traffic exits through a random Tor
exit in another country), a Secure Core server (a slow double hop) or a crowded
free-tier server. gluetun ANDs `server_selection.hostnames` and
`server_selection.names` with the countries and cities, so exitswitch excludes
them by sending the hostnames, and when needed the server names, of the
location's acceptable servers. Names are needed because a Secure Core entry
reuses the hostname of the server it exits through (it has its own server name
and entry IPs), so a hostname alone would still let gluetun pick it.

When `gluetun.serversFile` is set, on every swap and on the startup restore
exitswitch:

1. Reads gluetun's settings (`GET /v1/vpn/settings`) for the provider name, the
   VPN type (`server_selection.vpn`) and the `*_only` toggles.
2. Reads the server list fresh (gluetun's updater may rewrite it), at most 64 MiB,
   and decodes only that provider's entry and, per server, `vpn`, `country`,
   `city`, `hostname`, `server_name` and the boolean flags.
3. Keeps the servers whose VPN type equals gluetun's, whose country is one of
   the location's countries and whose city is one of its cities (when it has
   any), compared case-insensitively like gluetun; that have every flag a
   gluetun `*_only` toggle requires; that have none of the kinds
   `swap.exclude` excludes (`tor`, `secure_core`, `free`); and that have a
   hostname. Their de-duplicated, sorted hostnames go into the PUT (§7.1).
4. If an excluded server of the location shares a hostname with an allowed
   one, the allowed servers' names go into the PUT too (allowed servers
   without a name are then dropped, since gluetun's names filter cannot select
   them), and the hostname of any excluded server that would still match both
   lists is withdrawn. Otherwise `names` is sent as `[]`. Either way gluetun can
   pick exactly the allowed servers.

If the allowed set cannot be computed (gluetun's settings unreadable or
without a provider or VPN type, the server list missing, unreadable or without
the provider, or no server left), the swap is **not** failed: it sends
`"hostnames":[]` and `"names":[]` (clearing an earlier allow-list, which ANDed
with the new location would match nothing), logs a warning, increments
`exitswitch_server_filter_fallbacks_total{reason}` (§8) and sets
`serverFilterError` in the status (§5) until a later swap computes an allow-list
again. gluetun then picks among all of the location's servers, as without
server filtering.

Other gluetun filters (ISPs, categories, the OpenVPN protocol) are not mirrored;
gluetun still applies them on top of the allow-list.

Enforced by `TestSelect` (which also checks that no excluded server passes
gluetun's filter with the result), `TestLoad`, `TestLoadErrors`,
`TestSwapSendsAllowedHostnames`, `TestSwapServerFilterFallback`,
`TestServerFilterErrorClearsAfterAFilteredSwap` and
`TestRestoreReappliesServerFilter`.

## 3. Authorization

When `auth.identityHeader` is set, every request on `listen` must carry exactly
one non-empty value of that header (a trusted reverse proxy such as
`tailscale serve` sets it). If `auth.allow` is non-empty the value must match an
entry case-insensitively over ASCII only (no Unicode case folding, so lookalikes
such as the Kelvin sign do not match `k`). Otherwise the response is **403**
(JSON `{"error": ...}` under `/api/`, plain text elsewhere) and nothing reaches
gluetun. The caller's login is shown on the page and returned as `user` in the
status. Enforced by `TestAuthIdentityHeader` and `TestAllowed`.

When `auth.identityHeader` is empty (only allowed on a loopback `listen`), every
request must carry a `Host` that is a loopback IP literal or `localhost` (with
or without a port); anything else gets **403** `host not allowed`. This stops a
DNS-rebinding page from driving the API through a browser on the same machine.
Enforced by `TestNoIdentityHeaderOnLoopback` and `TestHostIsLoopback`.

The reverse proxy must strip any client-supplied copy of the header; exitswitch
trusts it as given. `tailscale serve` deletes incoming `Tailscale-User-*` headers
before setting its own, and sets none for tagged devices or Funnel requests.

## 4. Cross-site protection

`POST /select` and `PUT /api/v1/location` reject cross-site requests with **403**:

1. If `Sec-Fetch-Site` is present it must be `same-origin` or `none`.
2. Otherwise, if `Origin` is present, its host must equal the request `Host`
   (an identity-aware proxy such as `tailscale serve` forwards the original
   `Host`, so this holds behind it).
3. Requests with neither header (non-browser clients) are allowed.

`PUT /api/v1/location` also requires `Content-Type: application/json`
(parameters such as `charset` are allowed), else **415**. Request bodies are
limited to 4 KiB. Enforced by `TestCrossSiteRequestsRejected` and
`TestPutLocationRequestValidation`.

## 5. Endpoints on `listen`

All responses carry `X-Content-Type-Options: nosniff`, `Referrer-Policy:
no-referrer`, `X-Frame-Options: DENY`, `Cache-Control: no-store` and a CSP with
`default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`.
Unknown paths are 404 and wrong methods 405 (`TestRoutingAndMethods`). JSON
errors have the shape `{"error":"<message>"}`.

### `GET /`

Server-rendered HTML (`html/template`): caller login, current location, gluetun
VPN status, public IP, exit country and city, the last swap's result, and one
`<form method="post" action="/select">` button per location. It needs no
JavaScript: while a swap (including one sent by the startup restore) runs, the
page carries `<meta http-equiv="refresh" content="3; url=/">` and the buttons are
disabled. The refresh always targets `/`, because error pages are rendered at
`/select`, which only accepts POST. During a mismatch reconnect (§7.3) the page
also shows "Exit landed in <country>, reconnecting for another server (attempt N
of M)" (`TestConcurrentSwapDuringMismatchRetry`). The only
inline code is a `<style>` element authorized by a per-response CSP nonce
(`style-src 'nonce-...'`). Enforced by `TestIndexPage` and
`TestIndexPageEscapesIdentity`.

### `POST /select`

Form field `id`. Starts the swap in the background and answers **303** to `/`
(`TestFormSwapRedirects`). Errors re-render the page with a visible message:
**404** unknown id, **409** a swap is already in progress, **400** unreadable
form, **503** starting up (waiting for gluetun) or shutting down, **403** auth or
cross-site (plain text). Enforced by `TestFormSelectErrorPages` and
`TestConcurrentSwapConflict`.

### `GET /api/v1/status`

```json
{
  "user": "alice",
  "location": {"id": "jp", "label": "Japan (Tokyo)", "countries": ["Japan"], "cities": ["Tokyo"]},
  "swapping": false,
  "vpnStatus": "running",
  "publicIp": "203.0.113.7",
  "country": "Japan",
  "city": "Tokyo",
  "exitCountryMismatch": false,
  "gluetunError": "gluetun GET /v1/vpn/status: ...",
  "stateError": "renaming state file: ...",
  "serverFilterError": "server filter not applied (...): ...",
  "retry": {"attempt": 2, "max": 3, "country": "Norway"},
  "lastSwap": {"id": "jp", "result": "success", "error": "", "at": "2026-01-01T12:00:00Z", "by": "alice"}
}
```

- `user`: the identity header value, `""` when auth is off.
- `location`: the location exitswitch last applied or verified, or `null` when
  unknown (before the startup restore settles, or after a failed first swap). It
  keeps its last value even if a reload removes that location from the config.
- `swapping`: a swap is running (including one sent by the startup restore). It
  is `false` while the restore only waits for gluetun.
- `vpnStatus`, `publicIp`, `country`, `city`: read live from gluetun
  (`GET /v1/vpn/status`, `GET /v1/publicip/ip`, 3 s timeout each); empty when
  gluetun cannot be reached, with `gluetunError` (omitted when empty) explaining
  why. `country`/`city` come from gluetun's public-IP lookup, not the provider's
  server list.
- `stateError`: the last `stateFile` write error, omitted when empty; cleared
  by the next successful write (`TestStateWriteFailure`).
- `serverFilterError`: why the last swap or restore sent no server
  allow-list although `gluetun.serversFile` is set (§2.2), omitted when empty.
  The page shows it too (`TestSwapServerFilterFallback`).
- `retry`: `null` except while a mismatch reconnect (§7.3) runs. `attempt`
  counts connections, so the swap's own connection is attempt 1, the first
  reconnect is attempt 2, and `max` is `1 + swap.mismatchRetries`. `country` is
  the exit country of the connection being replaced. Always present.
- `exitCountryMismatch`: `true` when `country` loosely (case-insensitive,
  substring either way) matches none of the location's countries, computed when
  no swap is running. exitswitch reconnects first (§7.3), so this stays `true`
  only when every attempt exited elsewhere. Some providers route a server's
  traffic out of another country, and the lookup service may spell names
  differently.
- `lastSwap`: the most recent swap (including the startup restore), or `null`.
  `result` is one of the values in §8; `error` is omitted when empty; `by` is
  the login, `startup` for the restore, omitted when empty.

Enforced by `TestStatusAndLocationsJSON` and `TestSwapExitCountryMismatch`.

### `GET /api/v1/locations`

```json
{"current": "nl", "default": "nl", "locations": [
  {"id": "nl", "label": "Netherlands", "countries": ["Netherlands"], "cities": []}
]}
```

`current` is `""` when unknown. `countries` and `cities` are always arrays.
Enforced by `TestStatusAndLocationsJSON` and `TestHotReloadValid`.

### `PUT /api/v1/location`

Request: `Content-Type: application/json`, body `{"id":"jp"}` (unknown fields and
trailing data rejected). The call blocks until the swap finishes, including any
mismatch reconnects; the server's 30 s write timeout is lifted for this response
because the swap bounds itself with its own timeouts.

| Status | When |
|---|---|
| 200 | Swap succeeded; body is the status object above. |
| 400 | Malformed JSON, unknown field, trailing data, missing `id`, body over 4 KiB. |
| 403 | Auth failure, cross-site request, or (without `auth.identityHeader`) a non-loopback `Host`. |
| 404 | `id` is not a configured location (nothing is sent to gluetun). |
| 409 | Another swap, or the startup restore once gluetun answers, is in progress. |
| 415 | `Content-Type` is not `application/json`. |
| 502 | gluetun rejected or failed the PUT (its text is in `error`), or its settings rule a swap out (`custom` provider or unmanaged server filters, §2.1). |
| 503 | exitswitch is starting up and still waiting for gluetun (with `Retry-After: 5`), or shutting down (including a swap canceled by shutdown). |
| 504 | gluetun accepted the settings but the tunnel did not come up within the swap timeout (90 s). |

Enforced by `TestSwapHappyPath`, `TestSwapGluetunError`,
`TestSwapRefusedForIncompatibleGluetunSettings`, `TestSwapLostGluetunResponse`,
`TestSwapTimeout`, `TestConcurrentSwapConflict`, `TestShutdownDuringSwap`,
`TestRestoreWaitsForGluetunAndBlocksSwaps`, `TestUnknownIDRejected` and
`TestPutLocationRequestValidation`. If the client disconnects, the swap still
completes in the background.

## 6. Ops endpoints on `opsListen`

| Path | Response |
|---|---|
| `GET /healthz` | 200 `ok` whenever the process serves HTTP. |
| `GET /readyz` | 200 `ready` iff the config is loaded and the last gluetun probe (`GET /v1/vpn/status`, every 15 s and during the startup wait) succeeded; else 503. A 401 from gluetun counts as unreachable. |
| `GET /metrics` | Prometheus exposition of a dedicated registry: the metrics in §8 plus Go runtime and process collectors. |

The control API is never served here. Enforced by `TestOpsEndpoints`,
`TestRunHealthzBeforeGluetun` and `TestRestoreWaitsForGluetunAndBlocksSwaps`.

## 7. gluetun interaction

All requests go to `gluetun.url` plus an exact path, never with a trailing slash
or query string (gluetun routes on the raw request URI, so `?api_key=` breaks it).
When `EXITSWITCH_GLUETUN_APIKEY` is set, every request carries
`X-API-Key: <key>`. GETs time out after 10 s, the settings PUT after 60 s (it is
synchronous in gluetun: stop, then start). The client never uses an HTTP proxy
from the environment, so the key only ever reaches gluetun. Enforced by
`TestAPIKeyHeader`, `TestClientIgnoresEnvironmentProxy` and `TestSwapHappyPath`.

| Route | Use |
|---|---|
| `GET /v1/vpn/status` | Readiness probe and swap polling. |
| `GET /v1/publicip/ip` | Swap polling and status. |
| `GET /v1/vpn/settings` | Only `provider.name` and `provider.server_selection.{vpn,countries,cities,regions,hostnames,names,numbers}` plus its `*_only` booleans are decoded (none hold credentials); the rest of the body (which contains credentials) is discarded and never logged, and error bodies from this route are dropped (`TestSelectionReadsOnlyTheServerSelection`, `TestSelectionErrorHidesBody`). Optional: if gluetun's auth config does not grant it, swaps and the restore still work, but server filtering (§2.2) falls back on every swap. |
| `PUT /v1/vpn/settings` | The swap. |
| `PUT /v1/vpn/status` | Mismatch reconnects (§7.3): `{"status":"stopped"}`, then `{"status":"running"}`. Not sent when `swap.mismatchRetries` is 0 or the first exit matches. |

A gluetun role for exitswitch therefore needs `GET /v1/vpn/status`,
`PUT /v1/vpn/status`, `GET /v1/publicip/ip` and `PUT /v1/vpn/settings`, plus
optionally `GET /v1/vpn/settings`.

### 7.1 The swap PUT

Header `Content-Type: application/json` (and `X-API-Key` when configured). Body,
built only from the validated config location, never from request input:

```json
{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"]}}}
```

For a location without cities, `cities` is sent as an empty array so gluetun
clears any previous city (an absent or `null` list would keep it):

```json
{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[]}}}
```

With `gluetun.serversFile` set, the allowed hostnames and names (§2.2) are
added, each an empty array when not needed or not computable:

```json
{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":["jp-01.example.net","jp-02.example.net"],"names":["JP#1","JP#2"]}}}
```

Without it, `hostnames` and `names` are never sent. No other field is sent. Any 2xx counts as accepted; the plain-text body
(`running`, `crashed`, `settings left unchanged`, ...) is logged. A non-2xx is a
failure and its text (truncated to 512 bytes, folded to one line) becomes the
error. Enforced by `TestSelectionBody`, `TestSwapHappyPath`, `TestSetSelectionErrors`
and `TestSwapSendsAllowedHostnames`.

### 7.2 Swap sequence

1. The id is looked up in the running config (404 if absent) and the swap lock
   is taken without waiting (409 if held; 503 while the startup restore still
   waits for gluetun or after shutdown began).
2. `GET /v1/vpn/settings`; if it succeeds and reports the `custom` provider or
   an unmanaged server filter (§2.1), the swap is refused (`refused`). If it
   fails, the check is skipped. With `gluetun.serversFile` set, the allowed
   hostnames and names are computed (§2.2).
3. `GET /v1/publicip/ip` records the pre-swap IP (best effort).
4. `PUT /v1/vpn/settings`. A non-2xx answer is a definite failure: result
   `gluetun_error`, state untouched, current location unchanged
   (`TestSwapGluetunError`). Any other failure (transport error, the 60 s client
   timeout, shutdown) leaves the outcome unknown, because gluetun applies
   settings on its own context even when the client has gone. exitswitch then
   re-reads `GET /v1/vpn/settings` with a fresh 5 s deadline:
   - If the selection now equals what was sent (countries, cities and, when
     managed, hostnames and names), the PUT counts as accepted and
     the swap continues with step 5. During shutdown it stops after step 5 with
     result `canceled`.
   - Otherwise (or if the read fails) the result is `gluetun_error`, or
     `canceled` during shutdown, and state is untouched.

   Enforced by `TestSwapLostGluetunResponse` and `TestShutdownDuringSwap`.
5. On a 2xx: the id is written to `stateFile` atomically (temp file in the same
   directory, fsync, rename, directory fsync; content `{"id":"jp"}`), the
   current location and `exitswitch_current_location` are updated
   (`TestSaveLoadRoundTrip`). A state write failure is logged, counted in
   `exitswitch_state_write_failures_total` and shown as `stateError` in the
   status, and does not fail the swap (`TestStateWriteFailure`).
6. Poll `GET /v1/vpn/status` and `GET /v1/publicip/ip` every 1.5 s until the
   status is `running` and `public_ip` is non-empty and either differs from the
   pre-swap IP or was seen empty since the PUT (gluetun clears it on stop). When
   gluetun answered `settings left unchanged` there is no restart, so any
   running state with an IP counts (`TestSwapSettingsLeftUnchanged`). The wait
   is bounded by 90 s (`timeout`, `TestSwapTimeout`). The `running` and IP rules
   are enforced by `TestSwapWaitsForTheNewTunnel`.
7. If the exit `country` matches none of the location's countries, reconnect up
   to `swap.mismatchRetries` times (§7.3). If it still does not match, a warning
   is logged and `exitCountryMismatch` is set; the swap still ends as `success`
   (`TestSwapExitCountryMismatch`).

### 7.3 Exit-country mismatch reconnects

Some providers list a server under one country while its traffic exits in
another (for example Tor-exit or virtual-location servers), and the IP lookup may
spell a country differently. When a swap's tunnel is up and the exit `country`
is non-empty and loosely matches none of the location's countries, exitswitch
reconnects gluetun for a different server, up to `swap.mismatchRetries` times
(read when the swap starts, so a reload applies from the next swap):

1. Log at info (`exitCountry`, `attempt`, `max`), set `retry` in the status,
   increment `exitswitch_swap_mismatch_retries_total`.
2. `PUT /v1/vpn/status` `{"status":"stopped"}`, then `{"status":"running"}`,
   each answered with JSON `{"outcome":"..."}` (60 s timeout each). Re-sending
   the same settings would not reconnect: gluetun compares them with
   `reflect.DeepEqual` and answers `settings left unchanged`
   (gluetun v3.41.3 `internal/vpn/state/vpn.go:18-31`).
3. Wait for the tunnel exactly as in step 6, with the replaced connection's IP
   as the old IP (gluetun clears `public_ip` on stop, `internal/vpn/cleanup.go:16`).
4. Re-check the country.

How gluetun handles it (v3.41.3):

- The route is `PUT /v1/vpn/status` (`internal/server/vpn.go:32-56`, handler
  `setStatus` at :69-92). The body is `{"status":"stopped"|"running"}`; any other
  value is a 400 (`internal/server/wrappers.go:11-24`). The response is
  `{"outcome":"..."}` (`outcomeWrapper`, `wrappers.go:33-35`).
- `ApplyStatus` (`internal/loopstate/apply.go`) is synchronous and serialized.
  `stopped` acts only when the loop is `running`, and `running` acts only from
  `stopped` or `completed`; otherwise the outcome is `already <status>`. If the
  VPN has crashed, both calls are no-ops and gluetun's own crash loop reconnects
  with backoff; exitswitch just keeps waiting.
- Starting re-runs the loop (`internal/vpn/run.go`: `case <-l.start` ends the
  inner loop, and the outer loop re-reads the settings at :22). It then calls the
  provider's `GetConnection` (`internal/vpn/wireguard.go:22`,
  `internal/vpn/openvpn.go:26`), which filters servers and calls
  `pickConnection` (`internal/provider/utils/connection.go:41,78`).
- The pick is uniformly random among all matching servers
  (`internal/provider/utils/pick.go:21-57`, `rand.New(source).Intn(...)`, with
  the source seeded once in `internal/provider/providers.go:58`). It is not
  sticky, but it can pick the same server again (probability 1/n per attempt).
  With a WireGuard endpoint IP pinned it always returns that server
  (`getTargetIPConnection`), so retries cannot help (§2.1 says not to pin one).

Outcomes:

- A matching country ends the retries; the swap is `success` with no warning
  (`TestMismatchRetryThenMatch`).
- After the last retry still mismatches, the warning is logged and
  `exitCountryMismatch` is `true`; the result is still `success`
  (`TestMismatchRetriesExhausted`). With `mismatchRetries: 0` no status PUT is
  sent (`TestMismatchRetriesDisabled`).
- A failed reconnect (non-2xx or transport error on a status PUT: `gluetun_error`;
  tunnel wait: `timeout`; shutdown: `canceled`) ends the swap with that result.
  State was already persisted when the settings PUT was accepted and is left as
  is (`TestMismatchRetryFailureEndsSwap`, `TestShutdownDuringMismatchRetry`).
- The whole sequence holds the swap lock, so a concurrent swap gets 409
  (`TestConcurrentSwapDuringMismatchRetry`). A reload of `mismatchRetries`
  applies from the next swap (`TestMismatchRetriesHotReload`).
- The startup restore's swap retries the same way.

## 8. Metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `exitswitch_current_location` | gauge | `location` | 1 for the location last applied or verified, 0 for every other configured location. Series for removed locations are deleted; the gauge is never reset as a whole, so a scrape never sees it empty. |
| `exitswitch_swaps_total` | counter | `result` | Swaps by result: `success`, `gluetun_error`, `timeout`, `refused` (custom provider or unmanaged server filters), `canceled` (shutdown during a swap). All are pre-initialized to 0. Includes the startup restore when it sends a PUT. |
| `exitswitch_config_reload_failures_total` | counter | | Reloads rejected because the file was unreadable or invalid. Counted once per distinct bad content (or once per run of read errors). |
| `exitswitch_state_write_failures_total` | counter | | Failed `stateFile` writes after gluetun accepted a swap. |
| `exitswitch_swap_mismatch_retries_total` | counter | | Mismatch reconnects started (one per stop+start pair, §7.3). A swap that ends with the mismatch warning still counts as `success` in `exitswitch_swaps_total`. |
| `exitswitch_gluetun_reachable` | gauge | | 1 if the last gluetun probe succeeded, else 0. |
| `exitswitch_server_filter_fallbacks_total` | counter | `reason` | Swaps and restores that sent no server allow-list although `gluetun.serversFile` is set (§2.2): `gluetun_settings` (settings unreadable, or no provider or VPN type), `server_list` (file missing, unreadable or without the provider), `no_match` (no allowed server for the location). All are pre-initialized to 0. Never incremented without `gluetun.serversFile`. |

Enforced by `TestMismatchRetryThenMatch`, `TestMismatchRetriesExhausted`,
`TestSetCurrentLocation`, `TestSwapHappyPath`, `TestSwapGluetunError`,
`TestSwapTimeout`, `TestSwapRefusedForIncompatibleGluetunSettings`,
`TestShutdownDuringSwap`, `TestStateWriteFailure`,
`TestHotReloadInvalidKeepsOldConfig`, `TestSwapServerFilterFallback` and
`TestOpsEndpoints`.

## 9. Startup

1. Load and validate the config; any error exits 1.
2. Start the ops listener (if configured), then the UI/API listener, so
   `/healthz` answers within seconds even when gluetun is down and `/readyz`
   stays 503 until gluetun answers (`TestRunHealthzBeforeGluetun`). The startup
   restore takes the swap lock before the UI/API listener serves its first
   request, so no user swap can run ahead of it.
3. In the background, holding the swap lock:
   1. Probe gluetun with exponential backoff (1 s doubling to 30 s) until it
      answers. Meanwhile user swaps get 503 `starting up` with
      `Retry-After: 5`, and the page does not show a swap in progress. From
      here until the restore finishes they get 409.
   2. Choose the desired location: the `stateFile` id if it names a configured
      location, otherwise `default` (also when the file is missing, malformed or
      persistence is disabled).
   3. `GET /v1/vpn/settings`. If gluetun's countries and cities already equal
      the desired location's (set equality, case-insensitive; an absent and an
      empty city list are equal), and, with `gluetun.serversFile` set, its
      hostnames and names equal the allowed lists computed now (§2.2; empty
      when they cannot be computed, which is then reported as a fallback),
      nothing is sent. Otherwise the location is reapplied, so a gluetun
      started from its environment (countries only, no hostnames) is
      restricted to the allowed servers after every pod restart (`TestRestoreReappliesServerFilter`). If it reports the `custom`
      provider, nothing is sent and an error is logged. If the read fails (for
      example 401 because the role does not grant it), a warning is logged and
      the location is applied anyway.
   4. Otherwise apply it with the swap sequence of §7.2 (`by: "startup"`).

Enforced by `TestStateRestoreOnStartup` and
`TestRestoreWaitsForGluetunAndBlocksSwaps`.

## 10. Hot reload

Every 10 s exitswitch stats and reads the config path (following symlinks, so a
Kubernetes ConfigMap `..data` swap is seen) and compares the SHA-256 of the
content with the last one seen. The content hash is authoritative; mtime is not
used. On a change:

- Invalid or unreadable: the running config is kept, an error is logged and
  `exitswitch_config_reload_failures_total` is incremented
  (`TestHotReloadInvalidKeepsOldConfig`, `TestHotReloadMissingFile`).
- Valid: `locations`, `default`, `auth.allow`, `swap.mismatchRetries` and
  `swap.exclude` take effect immediately (the `swap` keys from the next swap)
  (`TestHotReloadValid`, `TestHotReloadConfigMapSymlinkSwap`).
- A changed `listen`, `opsListen`, `gluetun.url`, `gluetun.serversFile`,
  `stateFile` or `auth.identityHeader` is logged as `restart required` with the field name, and
  the running value is kept (`TestHotReloadRestartRequiredFieldsNotApplied`).

A reload never triggers a swap. If the current location is removed it stays
current (and in `exitswitch_current_location`) until the next swap.

## 11. Shutdown

On SIGTERM or SIGINT, in-flight swaps are canceled (result `canceled`, blocked
`PUT /api/v1/location` callers get 503, and the lost-response check of §7.2 step
4 still runs), new swaps get 503, then both servers shut down gracefully within
10 s. Enforced by `TestShutdownDuringSwap` and `TestRunHealthzBeforeGluetun`.

## 12. Runtime environment

exitswitch runs as a non-root user (uid 65532) with a read-only root
filesystem. It writes only the `stateFile` (and a temporary file beside it) and
needs no other writable path. `gluetun.serversFile` is only read, so gluetun's
data directory can be mounted read-only (gluetun itself must be able to write
it, as its updater refreshes the list there). With a read-only root filesystem the `stateFile`
directory must be a writable volume (an emptyDir keeps the choice across
container restarts, a PersistentVolumeClaim also across pod deletion), owned by
or group-writable for uid/gid 65532; otherwise every swap records a state write
failure and the choice is lost on restart.
