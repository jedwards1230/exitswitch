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
   reaches gluetun: the countries and cities sent come from the config entry.
2. exitswitch sends gluetun a partial VPN settings update that sets only the
   server-selection countries (and cities, cleared when the location has none). gluetun
   then reconnects.
3. It polls gluetun's VPN status and public IP until the tunnel is running with a new IP,
   or a timeout passes, and reports success or failure.
4. Once gluetun accepted the change, the location id is written to `stateFile`. On the
   next start exitswitch waits for gluetun and re-applies that location (or `default`
   when there is no state, or the saved id is no longer in the config).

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

# Where the last chosen location id is saved (written atomically). Empty
# disables persistence. Changing it requires a restart.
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
your VPN provider.

### Hot reload

exitswitch polls the config file about every 10 seconds (it does not rely on file-change
notifications, which miss the symlink swap Kubernetes uses to update a mounted
ConfigMap). `locations`, `default` and `auth.allow` take effect without a restart. An
invalid new config is rejected: the previous config stays active, an error is logged and
`exitswitch_config_reload_failures_total` increases. Changes to `listen`, `opsListen`,
`gluetun.url` or `stateFile` are logged as "restart required" and ignored until then.

### Environment variables and flags

| Name | Default | Purpose |
|---|---|---|
| `--config` / `EXITSWITCH_CONFIG` | `/etc/exitswitch/config.yaml` | Path of the config file. |
| `EXITSWITCH_GLUETUN_APIKEY` | unset | API key for gluetun's control server; when set it is sent on every gluetun request. |
| `--version` | | Print the version and exit. |

<!-- GLUETUN-AUTH: begin (API key header; owner to verify against gluetun) -->
The key is sent in the `X-API-Key` header, which gluetun's `apikey` auth method reads.
<!-- GLUETUN-AUTH: end -->

## Endpoints

On `listen` (all require the identity header when `auth.identityHeader` is set):

| Method and path | Purpose |
|---|---|
| `GET /` | The page: current location, gluetun VPN status, public IP and country, one button per location, and the caller's login. Works without JavaScript. |
| `POST /select` | Form submit with field `id`; swaps to that location. |
| `GET /api/v1/status` | Current location, VPN status and public IP as JSON. |
| `GET /api/v1/locations` | The configured locations as JSON. |
| `PUT /api/v1/location` | Body `{"id":"nl"}` with `Content-Type: application/json`; swaps to that location. |

On `opsListen` only:

| Path | Meaning |
|---|---|
| `GET /healthz` | The process is alive. |
| `GET /readyz` | The config is loaded and gluetun is reachable. |
| `GET /metrics` | Prometheus metrics. |

Exact request and response shapes and status codes are specified in
[`docs/CONTRACT.md`](docs/CONTRACT.md).

### Metrics

| Metric | Type | Meaning |
|---|---|---|
| `exitswitch_current_location{location}` | gauge | 1 for the active location id, 0 for the others. |
| `exitswitch_swaps_total{result}` | counter | Swaps attempted, by result. |
| `exitswitch_config_reload_failures_total` | counter | Config reloads rejected as invalid. |
| `exitswitch_gluetun_reachable` | gauge | 1 when the last call to gluetun succeeded. |

## Security model

- **Never expose `listen` directly.** It has no login of its own: it trusts the identity
  header, so anything that can reach the port can claim any identity. Bind it to
  loopback and let a reverse proxy that authenticates users and sets the header (for
  example `tailscale serve`, or an OAuth proxy) be the only way in. exitswitch refuses to
  start with a non-loopback `listen` and no `identityHeader`.
- **Restrict who may swap** with `auth.allow`. `tailscale serve` sets
  `Tailscale-User-Login` only for requests from user-owned devices; requests from tagged
  devices arrive without it and are rejected.
- **Cross-site requests are rejected.** State-changing requests (`POST /select`,
  `PUT /api/v1/location`) must be same-origin (`Sec-Fetch-Site` / `Origin` checked
  against `Host`), and the JSON API requires `Content-Type: application/json`, so another
  site cannot trigger a swap from a logged-in browser.
- **Only configured locations reach gluetun.** Requests select a location by id; unknown
  ids are rejected.
- **Give exitswitch its own gluetun role** that allows only the routes it calls, with its
  own API key.
- `opsListen` exposes no control surface and no location data beyond the metrics above.

## Kubernetes sidecar example

One Deployment with three containers sharing the pod's network namespace: gluetun
(the tunnel, with its control server on loopback), tailscale (serves the page on your
tailnet with identity headers), and exitswitch (on loopback, reachable only through
tailscale). Everything in `<angle brackets>` is a placeholder. This is a sketch to adapt,
not a drop-in manifest: check gluetun's and tailscale's documentation for your provider
and cluster.

Because the containers share one network namespace, gluetun's firewall filters all of
them: allow the kubelet's probes to reach `opsListen` with `FIREWALL_INPUT_PORTS`, and
allow in-cluster traffic (cluster DNS, for example) with `FIREWALL_OUTBOUND_SUBNETS`.
Everything else, including tailscale's own traffic, leaves through the VPN.

<!-- GLUETUN-AUTH: begin (gluetun control-server auth config; owner to verify roles/routes) -->
gluetun's control server reads its roles from a TOML auth config file. Give exitswitch a
role with only the routes it uses:

```toml
# auth-config.toml (stored in the gluetun-auth Secret below)
[[roles]]
name = "exitswitch"
routes = ["GET /v1/vpn/status", "PUT /v1/vpn/settings", "GET /v1/publicip/ip"]
auth = "apikey"
apikey = "<a-long-random-key>"
```
<!-- GLUETUN-AUTH: end -->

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

      volumes:
        - name: config
          configMap:
            name: exitswitch
        - name: gluetun-auth
          secret:
            secretName: gluetun-auth # key: config.toml (the auth config above)
        - name: tun
          hostPath:
            path: /dev/net/tun
            type: CharDevice
        # Use PersistentVolumeClaims for these two so the tailnet node and the
        # last chosen location survive pod restarts.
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
