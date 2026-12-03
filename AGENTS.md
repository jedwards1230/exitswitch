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
  status codes, metrics, gluetun calls). Read it before changing behavior.
- [docs/TESTING.md](docs/TESTING.md): test layers, the fake gluetun, and which tests
  enforce each invariant below.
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
2. **Partial settings body.** The swap sends gluetun a settings update containing only
   server-selection countries and cities (cities explicitly cleared when empty). Never
   read gluetun's full settings and write them back: that round-trips provider
   credentials and clobbers settings exitswitch does not own.
3. **Persist only after gluetun accepts.** `stateFile` is written (atomically) only once
   gluetun has accepted the settings request, so a failed swap never becomes the
   location restored at the next start.
4. **One swap at a time.** A swap holds a mutex; a concurrent request gets `409`, it
   never queues behind the running swap.
5. **Reload never changes listeners.** Hot reload applies `locations`, `default` and
   `auth.allow` only. `listen`, `opsListen`, `gluetun.url` and `stateFile` changes are
   logged as "restart required" and ignored; an invalid config keeps the old one.
6. **No identity header, no public listener.** With `auth.identityHeader` empty the
   process refuses to start unless `listen` is loopback. With it set, every request on
   `listen` must carry it (and match `auth.allow` when non-empty), and state-changing
   requests must also pass the cross-site check.
7. **`opsListen` serves only `/healthz`, `/readyz` and `/metrics`.** No control route
   and no unauthenticated page is ever mounted there.

## Gotchas

- **File-change notifications miss ConfigMap updates.** Kubernetes swaps a `..data`
  symlink rather than writing the file, so a watch on the file never fires. Reload
  polls (mtime/content hash, ~10s); a test that edits the config must wait for a poll,
  not an event. In a cluster, the kubelet adds up to a minute before the file changes.
- **Status "running" is not "swapped".** gluetun reports the VPN running again before
  its public-IP lookup refreshes, so the old IP can be served for a while. A swap
  succeeds only on running *and* a public IP different from the one before the swap.
- **The proxy is the authentication.** exitswitch never verifies who sent the identity
  header; anything that can reach `listen` directly can forge it. That is why a
  non-loopback `listen` without the header is refused, not merely warned about.
- **`tailscale serve` omits identity headers for tagged devices.** Requests from tagged
  nodes arrive without `Tailscale-User-Login` and get `403`; that is expected.
- **gluetun's firewall filters the whole pod.** Sidecars share gluetun's network
  namespace, so kubelet probes need `FIREWALL_INPUT_PORTS` and in-cluster destinations
  need `FIREWALL_OUTBOUND_SUBNETS`; loopback traffic is unaffected.
- **A gluetun `401`/`403` is a role problem.** gluetun's control server only answers
  routes its auth config grants to the caller's API key; check the role's routes
  before suspecting exitswitch.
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
