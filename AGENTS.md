# AGENTS.md

Guidance for coding agents working in this repository. Build, test, and lint commands
live in [CONTRIBUTING.md](CONTRIBUTING.md).

**exitswitch** hot-swaps the exit location of a gluetun VPN container. It serves a
server-rendered page and a small JSON API on `listen`, turns a chosen location id from
its config into a partial gluetun settings update, waits for the tunnel to come back
with a new public IP, and persists the choice. It runs as a sidecar sharing a network
namespace with gluetun and an identity-aware reverse proxy (typically `tailscale
serve`), and it trusts that proxy's identity header, so the design keeps the control
surface on loopback and treats every request value as untrusted.

- [docs/CONTRACT.md](docs/CONTRACT.md): the external contract (config keys, endpoints,
  status codes, JSON shapes, metrics, gluetun calls, startup and reload). Read it before
  changing behavior; it names the test that enforces each rule.
- [docs/TESTING.md](docs/TESTING.md): the fake gluetun and what each test file covers.
- [examples/config.yaml](examples/config.yaml): a commented config; keep it valid.
- Package depth: the doc comment at the top of each package.

## Commands

```bash
# Serve locally with the example config (needs a gluetun control server at
# gluetun.url; without one it serves /healthz but never becomes ready)
go run ./cmd/exitswitch --config examples/config.yaml
# One package, one test
go test -race ./internal/<package> -run <TestName>
# Print the stamped version (the image smoke test relies on this)
go run ./cmd/exitswitch --version
```

## Invariants (violations are bugs)

1. **Only config ids reach gluetun.** A request selects a location by `id`; the
   countries and cities sent to gluetun come from the config entry, never from request
   input. Unknown ids are rejected before any gluetun call.
2. **Partial settings, minimal reads.** The swap PUT carries only server-selection
   countries and cities, plus hostnames and names when `gluetun.serversFile` is set (computed
   from gluetun's server list, never from request input). Never write back gluetun's full settings: that round-trips
   provider credentials and clobbers settings exitswitch does not own. Reads of
   `GET /v1/vpn/settings` decode only the provider name and selection (VPN type,
   filters, `*_only` toggles), and neither that
   body nor its error body is ever logged.
3. **Persist only after gluetun accepts.** `stateFile` is written (atomically) only once
   gluetun has accepted the settings request, so a failed swap never becomes the
   location restored at the next start.
4. **One swap at a time.** A swap (and the startup restore) holds a mutex taken with
   `TryLock`; a concurrent request gets `409` (`503` while the restore still waits for
   gluetun), it never queues. `Start` takes the lock for the restore before the control
   listener serves.
5. **Reload never changes listeners or identity.** Hot reload applies `locations`,
   `default`, `auth.allow`, `swap.mismatchRetries` and `swap.exclude` only. `listen`,
   `opsListen`, `gluetun.url`, `gluetun.serversFile`, `stateFile`
   and `auth.identityHeader` changes are logged as "restart required" and ignored; an
   invalid config keeps the old one.
6. **No identity header, no public listener.** With `auth.identityHeader` empty the
   process refuses to start unless `listen` is loopback, and every request must carry a
   loopback `Host` (DNS-rebinding guard). With it set, every request on
   `listen` must carry exactly one non-empty value (matching `auth.allow` when
   non-empty), and state-changing requests must also pass the cross-site check.
7. **`opsListen` serves only `/healthz`, `/readyz` and `/metrics`.** No control route
   and no unauthenticated page is ever mounted there.

## Gotchas

- **gluetun's `running` is not "tunnel up".** It means the VPN process started without
  an error for 100 ms. Tunnel-up work happens afterwards: `public_ip` is cleared to `""`
  when the VPN stops and refilled only once the new tunnel is up. A swap succeeds on
  `running` plus a non-empty IP that differs from the pre-swap one or was seen empty
  since the PUT; checking `running` alone reports success with the old exit.
- **`"cities": []` and an absent `cities` are not the same.** gluetun's patch keeps a
  list that is absent or `null` and clears one sent as `[]`. An `omitempty` on the PUT
  body silently keeps the previous city (CONTRACT.md §7.1).
- **Never put a query string on a gluetun URL.** gluetun's v1 handlers route on the raw
  request URI, so `?api_key=...` passes auth and then fails with 400. The key goes in
  `X-API-Key`; paths are exact, and a trailing slash is a 404.
- **gluetun answers 401, not 403, for a route its auth config does not grant the key.**
  A 401 on `GET /v1/vpn/status` keeps `/readyz` at 503; a 401 on `GET /v1/vpn/settings`
  is tolerated (the check it feeds is skipped). Defining any gluetun role also removes
  its built-in public role, so unauthenticated reads start failing too.
- **Reload polls a content hash.** Kubernetes updates a ConfigMap by swapping a `..data`
  symlink, which file-change watches miss and which can keep mtimes, so reload hashes
  the content every ~10 s. A test that edits the config must wait for a poll, not an
  event; in a cluster the kubelet adds up to a minute before the file changes.
- **Startup holds the swap lock.** While the restore waits for gluetun, user swaps get
  503 (`ErrStartingUp`) and the page does not claim a swap is running; once gluetun
  answers and until the restore settles they get 409. Tests that swap must first wait
  for the restore (the harness's `waitRestored`).
- **Identical settings never reconnect.** gluetun compares a settings PUT with the
  current settings (`reflect.DeepEqual`) and answers `settings left unchanged` without
  restarting. To get a fresh random server for the same selection (the mismatch
  retry), stop and start the loop with `PUT /v1/vpn/status` (`stopped`, then
  `running`). Both answer `already <status>` instead of acting when the loop is not
  in the expected state (for example crashed), so always wait on the tunnel after.
- **gluetun never excludes special servers.** Its `*_ONLY` toggles narrow a selection
  to Tor, Secure Core or free servers; nothing keeps them out, so a country can land
  on a Tor exit elsewhere. The only lever is the hostnames and names filters (ANDed
  with the countries), which is why server filtering sends the allowed hostnames and
  why a fallback must send `"hostnames":[]`, not omit it: a stale allow-list from the
  old location ANDed with the new country matches nothing.
- **Secure Core entries share hostnames.** A Secure Core entry reuses the hostname of
  the server it exits through (different server name and entry IPs), so a hostname
  allow-list alone still lets gluetun pick it. `serverlist.Select` then adds the
  allowed server names; never drop that step to "simplify" the payload.
- **A failed settings PUT may still have switched.** gluetun applies settings on its own
  context, so a lost response (timeout, transport error, shutdown) is followed by a
  re-read of the selection; only a non-2xx answer is a definite rejection.
- **The proxy is the authentication.** exitswitch never verifies who sent the identity
  header; anything that can reach `listen` directly can forge it. That is why a
  non-loopback `listen` without the header is refused, not merely warned about.
- **`tailscale serve` omits identity headers for tagged devices.** Requests from tagged
  nodes (and Funnel) arrive without `Tailscale-User-Login` and get `403`; that is
  expected.
- **gluetun's firewall filters the whole pod.** Sidecars share gluetun's network
  namespace, so kubelet probes need `FIREWALL_INPUT_PORTS` and in-cluster destinations
  need `FIREWALL_OUTBOUND_SUBNETS`; loopback traffic is unaffected.
- **The version is stamped into `main.version`.** The Dockerfile and release workflow
  set it with `-ldflags -X main.version=...`; renaming or moving that variable silently
  leaves every build reporting `dev`. CI's smoke test catches it via `--version`.
- **The image has no shell.** It is distroless static, so there is no `sh` to exec into;
  use `--version` and the `opsListen` endpoints to inspect a running container.

## Where knowledge goes

| Destination | Holds |
|---|---|
| Agent-local memory | machine-specific facts: tool paths, local Docker setup |
| This repo (this file, `docs/`, package doc comments) | everything needed to work here: gotchas, invariants, contract, test strategy |
