# exitswitch

[![CI](https://github.com/jedwards1230/exitswitch/actions/workflows/ci.yml/badge.svg)](https://github.com/jedwards1230/exitswitch/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Hot-swap the exit location of a [gluetun](https://github.com/qdm12/gluetun) VPN container
from a tiny web page or a JSON API.

exitswitch is a small Go service that runs next to gluetun, typically as a sidecar in the
same pod, behind an identity-aware reverse proxy such as `tailscale serve`. You define a
short list of named locations in a config file; the page shows where the tunnel exits
right now and offers one button per location. Pressing one tells gluetun to reconnect
through a server in that country (and optionally city), waits until the tunnel is back
up with a new public IP, and remembers the choice across restarts.

## How it works

exitswitch talks only to gluetun's HTTP control server at `gluetun.url`:

1. A swap request names a location **id** from the config. Nothing else from the request
   reaches gluetun: the countries and cities sent come from the config entry. An unknown
   id is rejected before any gluetun call.
2. If gluetun lets it read the VPN settings, exitswitch checks them first and refuses to
   swap when the provider is gluetun's `custom` provider (no server list) or when
   gluetun has server filters exitswitch does not manage (regions, hostnames, names or
   numbers), which would be ANDed with the new country and match no server.
3. exitswitch sends gluetun a partial VPN settings update that sets only the
   server-selection countries and cities (cities cleared when the location has none).
   With `gluetun.serversFile` set it also sets the hostnames (and, when needed, server
   names) of the location's servers that are not Tor, Secure Core or free-tier servers
   (see
   [Excluding special servers](#excluding-tor-secure-core-and-free-servers)).
   gluetun stops the VPN and starts it again with a server picked from those filters.
4. It polls gluetun's VPN status and public IP until the VPN is `running` with a public
   IP that is new (or reappeared after gluetun cleared it during the restart), or until
   90 seconds pass, and reports success or failure.
   If the exit country is not one of the location's countries (some servers exit
   elsewhere), it asks gluetun to stop and start the VPN, which picks another random
   matching server, up to `swap.mismatchRetries` times (default 2) before warning.
   If gluetun's answer to the update is lost (a timeout or a dropped connection),
   exitswitch re-reads its selection: gluetun applies settings even when the client has
   gone, so a matching selection counts as accepted.
5. Once gluetun has accepted the change, the location id is written to `stateFile`. On
   the next start exitswitch waits for gluetun and re-applies that location (or
   `default` when there is no saved state or the saved id is no longer configured),
   skipping the update when gluetun already uses it (including, with server filtering
   on, the allowed hostnames and names).

Only one swap runs at a time; a second request during a swap gets `409 Conflict`.

## Install

Multi-arch images (`linux/amd64`, `linux/arm64`) are published to GHCR on each release:

```bash
docker pull ghcr.io/jedwards1230/exitswitch:<version>
```

The image is distroless (`gcr.io/distroless/static`), runs as uid/gid `65532`, and
reads its config from `/etc/exitswitch/config.yaml`. To build from source:

```bash
go build ./cmd/exitswitch
```

## Configuration

The config file is YAML. A commented example lives in
[`examples/config.yaml`](examples/config.yaml); the full schema:

```yaml
# UI + JSON API. Keep it on loopback and put an identity-aware reverse proxy in
# front. Changing it requires a restart.
listen: "127.0.0.1:8080"

# Serves ONLY /healthz, /readyz and /metrics. Optional; empty disables it.
# Changing it requires a restart.
opsListen: "0.0.0.0:9090"

gluetun:
  # gluetun's HTTP control server. Changing it requires a restart.
  url: "http://127.0.0.1:8000"
  # gluetun's server list (mount gluetun's /gluetun directory read-only).
  # When set, swaps keep gluetun off the server kinds in swap.exclude. Empty
  # (the default) disables this. Changing it requires a restart.
  serversFile: "/gluetun/servers.json"

# Where the last chosen location id is saved (written atomically). Empty
# disables persistence. The directory must be writable: with a read-only root
# filesystem, mount an emptyDir or PersistentVolumeClaim there. Changing it
# requires a restart.
stateFile: "/var/lib/exitswitch/state.json"

auth:
  # Header carrying the caller's login, set by a trusted reverse proxy
  # (`tailscale serve` sets Tailscale-User-Login). When set, every request on
  # `listen` must carry a non-empty value. When empty, exitswitch refuses to
  # start unless `listen` is a loopback address.
  identityHeader: "Tailscale-User-Login"
  # Logins allowed to use the page and API. Empty = any request that carries
  # the header.
  allow: []

swap:
  # When a swap exits in a country that is not one of the location's
  # countries, reconnect gluetun (a new random matching server) up to this many
  # times before warning. 0 = warn only. Default 2, range 0-10.
  mismatchRetries: 2
  # Server kinds kept out of every swap when gluetun.serversFile is set. Each
  # defaults to true.
  exclude:
    tor: true         # exit through a random Tor exit, often in another country
    secureCore: true  # double hop through another country
    free: true        # the provider's crowded free tier

# Location id applied when no saved state exists.
default: nl

locations:
  - id: nl                      # stable id used by the API and the state file
    label: Netherlands          # shown on the page
    countries: ["Netherlands"]  # gluetun server-selection countries
    cities: []                  # optional gluetun server-selection cities
  - id: jp
    label: Japan (Tokyo)
    countries: ["Japan"]
    cities: ["Tokyo"]
  - id: ca
    label: Canada
    countries: ["Canada"]
  - id: se
    label: Sweden
    countries: ["Sweden"]
```

Country and city names must be spelled the way gluetun's server list spells them for
your VPN provider (gluetun compares them case-insensitively). A name gluetun does not
know makes the swap fail with gluetun's error, which lists the valid choices.

Validation is strict, and an invalid file stops exitswitch from starting:

- Unknown keys are errors, so a typo cannot silently disable a setting.
- `listen` is required. `opsListen` is optional but must differ from `listen`.
- `gluetun.url` defaults to `http://127.0.0.1:8000`; it must be `http` or `https` with a
  host and no credentials, query or fragment. A trailing `/` is trimmed.
- Location ids match `^[a-z0-9][a-z0-9-]{0,31}$` and are unique; `label` defaults to the
  id; every location needs at least one country; `default` must be a configured id.
- `auth.allow` entries are matched case-insensitively.
- `swap.mismatchRetries` is an integer from 0 to 10 (default 2).
- `swap.exclude.tor`, `swap.exclude.secureCore` and `swap.exclude.free` are booleans
  (default `true`); they only act when `gluetun.serversFile` is set.
- The file must be a regular file (a symlink to one is fine) of at most 1 MiB.

The full field reference is in [`docs/CONTRACT.md`](docs/CONTRACT.md) §2.

### Excluding Tor, Secure Core and free servers

gluetun picks a random server among those matching the selected country and city, and
it has no filter that *excludes* special servers: `TOR_ONLY`, `SECURE_CORE_ONLY` and
`FREE_ONLY` only narrow a selection to them. A plain country selection can therefore
land on a Tor server, whose traffic exits through a random Tor exit (usually in another
country), a Secure Core server (a slow double hop) or a crowded free-tier server.

Set `gluetun.serversFile` to gluetun's server list (`/gluetun/servers.json`, kept fresh
by gluetun's updater) and exitswitch adds the hostnames of the location's acceptable
servers to every swap. gluetun ANDs them with the countries and cities, so it can only
pick one of those. A Secure Core entry reuses the hostname of the server it exits
through, so when that happens exitswitch also sends the acceptable servers' names
(gluetun ANDs those too). On each swap and at startup exitswitch reads the file fresh, takes
the provider, VPN type and `*_ONLY` toggles from `GET /v1/vpn/settings`, and keeps the
location's servers of that VPN type that satisfy the toggles and are none of the kinds
in `swap.exclude`. At startup it also reapplies the location when gluetun's hostnames
and names are not those lists, so a gluetun started from its own `SERVER_COUNTRIES` is restricted
after every pod restart.

If the allowed set cannot be computed (the file is missing or unreadable, gluetun's
settings cannot be read, or no server of the location is left), the swap still
happens without a server allow-list, as it would without this setting. That is logged
as a warning, counted in `exitswitch_server_filter_fallbacks_total`, and shown as
`serverFilterError` in the status and on the page. With this setting exitswitch owns
gluetun's hostnames and names filters, so do not set `SERVER_HOSTNAMES` or
`SERVER_NAMES` yourself.

### Hot reload

exitswitch re-reads the config file about every 10 seconds and compares a hash of its
content (it does not rely on file-change notifications, which miss the symlink swap
Kubernetes uses to update a mounted ConfigMap). `locations`, `default`, `auth.allow`,
`swap.mismatchRetries` and `swap.exclude` (both from the next swap on)
take effect without a restart. An invalid new config is rejected: the previous config
stays active, an error is logged and `exitswitch_config_reload_failures_total` increases.
Changes to `listen`, `opsListen`, `gluetun.url`, `gluetun.serversFile`, `stateFile` or
`auth.identityHeader` are logged as "restart required" and ignored until then. A reload never triggers a swap.

### Environment variables and flags

| Name | Default | Purpose |
|---|---|---|
| `--config` / `EXITSWITCH_CONFIG` | `/etc/exitswitch/config.yaml` | Path of the config file. |
| `EXITSWITCH_GLUETUN_APIKEY` | unset | API key for gluetun's control server; when set it is sent on every gluetun request. |
| `--version` | | Print the version and exit. |

The key is sent in the `X-API-Key` header, which gluetun's `apikey` auth method reads.
exitswitch never uses gluetun's `?api_key=` query form: gluetun's v1 routes match on the
raw request URI, so a query string makes them fail. Which routes the key may call is set
in gluetun's auth config; see [Preparing gluetun](#preparing-gluetun).

### Startup

1. The config is loaded and validated; any error exits with status 1.
2. The ops listener starts first, then the UI/API listener, so `/healthz` answers even
   while gluetun is down. `/readyz` stays `503` until gluetun's control server answers.
   The startup restore takes the swap lock before the UI/API listener serves its first
   request.
3. In the background exitswitch waits for gluetun (backoff from 1 to 30 seconds), then
   restores the saved or default location. While it waits for gluetun, user swaps get
   `503` with `Retry-After`; once gluetun answers and until the restore settles they
   get `409`, and the page shows a swap in progress only while an update is applied.

## Endpoints

On `listen` (all require the identity header when `auth.identityHeader` is set):

| Method and path | Purpose |
|---|---|
| `GET /` | The page: current location, gluetun VPN status, public IP and country, one button per location, and the caller's login. Works without JavaScript. |
| `POST /select` | Form submit with field `id`; swaps to that location. |
| `GET /api/v1/status` | Current location, VPN status and public IP as JSON. |
| `GET /api/v1/locations` | The configured locations as JSON. |
| `PUT /api/v1/location` | Body `{"id":"nl"}` with `Content-Type: application/json`; swaps to that location and answers when the swap has finished. |

`PUT /api/v1/location` answers `200` with the status object on success, `404` for an
unknown id, `409` while another swap or the startup restore runs, `415` without a JSON
`Content-Type`, `502` when gluetun rejects the update (or its settings rule a swap out:
the `custom` provider or unmanaged server filters), `503` while exitswitch is starting
up and waiting for gluetun or shutting down, and `504` when the tunnel does not come
back within 90 seconds. A missing or disallowed identity, a cross-site swap request, or
(without `auth.identityHeader`) a non-loopback `Host` gets `403`.

On `opsListen` only:

| Path | Meaning |
|---|---|
| `GET /healthz` | The process is serving HTTP. |
| `GET /readyz` | The config is loaded and the last probe of gluetun (every 15 s) succeeded. A `401` from gluetun counts as unreachable. |
| `GET /metrics` | Prometheus metrics. |

The JSON shapes of the status and locations responses, and every status code, are
specified in [`docs/CONTRACT.md`](docs/CONTRACT.md) §5 and §6.

### Metrics

| Metric | Type | Meaning |
|---|---|---|
| `exitswitch_current_location{location}` | gauge | 1 for the active location id, 0 for the others. |
| `exitswitch_swaps_total{result}` | counter | Swaps attempted (including the startup restore when it sends an update), by `result`: `success`, `gluetun_error`, `timeout`, `refused` (custom provider or unmanaged server filters) or `canceled` (shutdown). |
| `exitswitch_config_reload_failures_total` | counter | Config reloads rejected as invalid. |
| `exitswitch_swap_mismatch_retries_total` | counter | Reconnects requested because a swap exited in the wrong country (the swap itself still counts as `success`). |
| `exitswitch_state_write_failures_total` | counter | Failed writes of `stateFile` after gluetun accepted a swap (the swap still succeeds; the status shows `stateError`). |
| `exitswitch_gluetun_reachable` | gauge | 1 when the last probe of gluetun succeeded. |
| `exitswitch_server_filter_fallbacks_total{reason}` | counter | Swaps sent without a server allow-list although `gluetun.serversFile` is set, by `reason`: `gluetun_settings`, `server_list` or `no_match` (the status shows `serverFilterError`). |

## Security model

- **Never expose `listen` directly.** It has no login of its own: it trusts the identity
  header, so anything that can reach the port can claim any identity. Bind it to
  loopback and let a reverse proxy that authenticates users and sets the header (for
  example `tailscale serve`, or an OAuth proxy) be the only way in. exitswitch refuses to
  start with a non-loopback `listen` and no `identityHeader`. Without `identityHeader`
  it also answers `403` to any request whose `Host` is not a loopback address or
  `localhost`, so a DNS-rebinding web page cannot drive it through a local browser.
- **The proxy must overwrite the header.** exitswitch accepts exactly one non-empty value
  and trusts it as given, so the proxy must delete any client-supplied copy before
  setting its own. `tailscale serve` does: it deletes incoming `Tailscale-User-*` headers
  on every proxied request and sets `Tailscale-User-Login` only for requests from
  user-owned devices. Requests from tagged devices (and Funnel requests) arrive without
  it and get `403`. Check the same property before putting any other proxy in front.
- **Restrict who may swap** with `auth.allow` (logins compared case-insensitively over
  ASCII only, so Unicode lookalikes do not match).
- **Cross-site requests are rejected.** State-changing requests (`POST /select`,
  `PUT /api/v1/location`) must be same-origin (`Sec-Fetch-Site` / `Origin` checked
  against `Host`), and the JSON API requires `Content-Type: application/json`, so another
  site cannot trigger a swap from a logged-in browser.
- **Only configured locations reach gluetun.** Requests select a location by id; unknown
  ids are rejected.
- **Give exitswitch its own gluetun role** with its own API key and only the routes it
  calls (see below). `GET /v1/vpn/settings` returns gluetun's VPN credentials to whoever
  holds the key; exitswitch decodes only the provider name and server selection from it
  and never logs the body, but grant that route only if you want what it enables.
- `opsListen` exposes no control surface and no location data beyond the metrics above.

## Preparing gluetun

exitswitch needs gluetun's control server and a role that lets its API key call these
routes (checked against gluetun v3.41.3):

| Route | Needed | Used for |
|---|---|---|
| `GET /v1/vpn/status` | yes | readiness probe and waiting for the tunnel |
| `PUT /v1/vpn/status` | yes, unless `swap.mismatchRetries` is 0 | reconnecting (stop, then start) when the exit country is wrong |
| `GET /v1/publicip/ip` | yes | waiting for the new exit IP; the page and status |
| `PUT /v1/vpn/settings` | yes | the swap |
| `GET /v1/vpn/settings` | optional; needed for `gluetun.serversFile` | at startup, skipping the update when gluetun already uses the restored location; before each swap, refusing the `custom` provider and reading the provider, VPN type and `*_ONLY` toggles for server filtering |

Without `GET /v1/vpn/settings`, the startup restore applies the saved location
unconditionally, so gluetun may reconnect at each exitswitch restart even when nothing
changed, and the custom-provider and server-filter checks are skipped, so a swap on
that provider fails with gluetun's validation error, and a stale filter ends in a
timeout, instead of a clear refusal. Server filtering also falls back on every swap,
since the provider and VPN type are unknown. With it, the key can read
the VPN credentials, as noted above.

gluetun reads roles from a TOML file at `HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH`
(default `/gluetun/auth/config.toml`; gluetun lowercases this value, so keep the path
lowercase):

```toml
[[roles]]
name = "exitswitch"
auth = "apikey"
apikey = "<a-long-random-key>"
routes = [
  "GET /v1/vpn/status",
  "PUT /v1/vpn/status", # mismatch reconnects; omit only with swap.mismatchRetries: 0
  "GET /v1/publicip/ip",
  "PUT /v1/vpn/settings",
  "GET /v1/vpn/settings", # optional, see above
]

# Defining any role removes gluetun's built-in public role, so every route not
# granted above now answers 401 to everyone. If something else needs
# unauthenticated reads, grant them explicitly:
# [[roles]]
# name = "public"
# auth = "none"
# routes = ["GET /v1/vpn/status", "GET /v1/publicip/ip"]
```

Instead of a file, `HTTP_CONTROL_SERVER_AUTH_DEFAULT_ROLE` can hold one role as JSON,
for example `{"auth":"apikey","apikey":"<a-long-random-key>"}`. It covers every route
that no file role covers, so that key can call all of them, `GET /v1/vpn/settings`
included.

Two gluetun settings make swaps fail:

- **Other server filters.** gluetun ANDs every server filter, and exitswitch sets only
  countries and cities (and hostnames and names with `gluetun.serversFile`). Do not set
  `SERVER_REGIONS`, `SERVER_HOSTNAMES`, `SERVER_NAMES`,
  `SERVER_NUMBER` or a fixed endpoint IP (`OPENVPN_ENDPOINT_IP`,
  `WIREGUARD_ENDPOINT_IP`): combined with a new country they match no server, gluetun
  keeps retrying, and the swap times out. Policy filters such as ISPs, categories and
  the `*_ONLY` toggles are left alone, so every configured location must have servers
  that satisfy them.
- **The `custom` provider** has no server list to select from, so it cannot be swapped.

## Kubernetes sidecar example

One Deployment with three containers sharing the pod's network namespace: gluetun
(the tunnel, with its control server on loopback), tailscale (serves the page on your
tailnet with identity headers), and exitswitch (on loopback, reachable only through
tailscale). Everything in `<angle brackets>` is a placeholder. This is a sketch to adapt,
not a drop-in manifest: check gluetun's and tailscale's documentation for your provider
and cluster. The tailnet needs HTTPS certificates enabled for `tailscale serve` to
terminate HTTPS.

Because the containers share one network namespace, gluetun's firewall filters all of
them: allow the kubelet's probes to reach `opsListen` with `FIREWALL_INPUT_PORTS`, and
allow in-cluster traffic (cluster DNS, for example) with `FIREWALL_OUTBOUND_SUBNETS`.
Everything else, including tailscale's own traffic, leaves through the VPN.

The `gluetun-auth` Secret holds the TOML above under the key `config.toml`, and the
`exitswitch-gluetun-apikey` Secret holds the same API key.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: exitswitch
  namespace: example
data:
  config.yaml: |
    listen: "127.0.0.1:8080"
    opsListen: "0.0.0.0:9090"
    gluetun:
      url: "http://127.0.0.1:8000"
      serversFile: "/gluetun/servers.json"   # gluetun's data dir, mounted read-only
    stateFile: "/var/lib/exitswitch/state.json"
    auth:
      identityHeader: "Tailscale-User-Login"
      allow: ["<your-tailnet-login>"]
    default: nl
    locations:
      - id: nl
        label: Netherlands
        countries: ["Netherlands"]
      - id: jp
        label: Japan
        countries: ["Japan"]
      - id: se
        label: Sweden
        countries: ["Sweden"]
  # tailscale serve: proxy HTTPS on the tailnet to exitswitch on loopback.
  serve.json: |
    {
      "TCP": {"443": {"HTTPS": true}},
      "Web": {
        "${TS_CERT_DOMAIN}:443": {
          "Handlers": {"/": {"Proxy": "http://127.0.0.1:8080"}}
        }
      }
    }
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: exitswitch
  namespace: example
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: exitswitch
  template:
    metadata:
      labels:
        app: exitswitch
    spec:
      containers:
        - name: gluetun
          image: qmcgaw/gluetun:<version>
          securityContext:
            capabilities:
              add: ["NET_ADMIN"]
          env:
            - name: VPN_SERVICE_PROVIDER
              value: "<your-provider>"
            - name: VPN_TYPE
              value: "wireguard"
            - name: WIREGUARD_PRIVATE_KEY
              valueFrom:
                secretKeyRef:
                  name: gluetun-vpn
                  key: wireguard-private-key
            - name: SERVER_COUNTRIES
              value: "Netherlands"
            # Plus whatever else your provider needs (WIREGUARD_ADDRESSES, ...).
            # No other server filter: see "Preparing gluetun".
            # Control server on loopback only, with the auth config above.
            - name: HTTP_CONTROL_SERVER_ADDRESS
              value: "127.0.0.1:8000"
            - name: HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH
              value: "/gluetun/auth/config.toml"
            # Let the kubelet reach exitswitch's probes on opsListen.
            - name: FIREWALL_INPUT_PORTS
              value: "9090"
            # In-cluster destinations that must bypass the tunnel (cluster DNS).
            - name: FIREWALL_OUTBOUND_SUBNETS
              value: "<your-pod-cidr>,<your-service-cidr>"
          volumeMounts:
            # gluetun's data directory; it writes servers.json here.
            - name: gluetun-data
              mountPath: /gluetun
            - name: gluetun-auth
              mountPath: /gluetun/auth
              readOnly: true
            - name: tun
              mountPath: /dev/net/tun

        - name: tailscale
          image: tailscale/tailscale:<version>
          env:
            - name: TS_AUTHKEY
              valueFrom:
                secretKeyRef:
                  name: tailscale-auth
                  key: authkey
            - name: TS_HOSTNAME
              value: "exitswitch"
            - name: TS_USERSPACE
              value: "true"
            # Keep node state on a volume instead of a Kubernetes Secret.
            - name: TS_KUBE_SECRET
              value: ""
            - name: TS_STATE_DIR
              value: "/var/lib/tailscale"
            - name: TS_SERVE_CONFIG
              value: "/config/serve.json"
          volumeMounts:
            - name: tailscale-state
              mountPath: /var/lib/tailscale
            - name: config
              mountPath: /config
              readOnly: true

        - name: exitswitch
          image: ghcr.io/jedwards1230/exitswitch:<version>
          env:
            - name: EXITSWITCH_GLUETUN_APIKEY
              valueFrom:
                secretKeyRef:
                  name: exitswitch-gluetun-apikey
                  key: apikey
          ports:
            - name: ops
              containerPort: 9090
          readinessProbe:
            httpGet:
              path: /readyz
              port: ops
          livenessProbe:
            httpGet:
              path: /healthz
              port: ops
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            runAsNonRoot: true
            capabilities:
              drop: ["ALL"]
          volumeMounts:
            - name: config
              mountPath: /etc/exitswitch
              readOnly: true
            - name: state
              mountPath: /var/lib/exitswitch
            # gluetun's server list for gluetun.serversFile.
            - name: gluetun-data
              mountPath: /gluetun
              readOnly: true

      volumes:
        - name: config
          configMap:
            name: exitswitch
        - name: gluetun-data
          emptyDir: {}
        - name: gluetun-auth
          secret:
            secretName: gluetun-auth # key: config.toml (the auth config above)
        - name: tun
          hostPath:
            path: /dev/net/tun
            type: CharDevice
        # Use PersistentVolumeClaims for these two so the tailnet node and the
        # last chosen location survive pod restarts (with a pod-level
        # securityContext fsGroup: 65532 so exitswitch can write its state).
        - name: tailscale-state
          emptyDir: {}
        - name: state
          emptyDir: {}
```

The `config` volume holds both `config.yaml` and `serve.json`; exitswitch reads only
`config.yaml`. With the example above the page is served at
`https://exitswitch.<your-tailnet>.ts.net/`, and a swap from a script on one of your
(untagged) devices looks like:

```bash
curl -X PUT -H 'Content-Type: application/json' -d '{"id":"jp"}' \
  https://exitswitch.<your-tailnet>.ts.net/api/v1/location
```

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for build, test and release details.

## License

[MIT](LICENSE)
