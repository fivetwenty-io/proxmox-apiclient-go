# proxmox-apiclient-go

A typed Go client for the REST APIs of Proxmox VE 9.x, Proxmox Backup Server, and Proxmox Datacenter Manager.

## Installation

```bash
go get github.com/fivetwenty-io/proxmox-apiclient-go/v3
```

## Quickstart

### Authenticate with a ticket (username/password)

```go
package main

import (
    "context"
    "fmt"
    "log"

    pve "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/version"
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/access"
)

func main() {
    ctx := context.Background()

    client, err := pve.NewClient(pve.Options{
        Host:      "pve.example.com",
        Username:  "root@pam",
        Password:  "secret",
        AutoLogin: true,
    })
    if err != nil {
        log.Fatal(err)
    }
    defer client.Logout()

    // Call a hand-crafted endpoint
    vsvc := version.New(client)
    ver, err := vsvc.Get(ctx)
    if err != nil {
        log.Fatal(err)
    }
    fmt.Println("PVE version:", ver.Version)

    // Call a generated namespace
    asvc := access.New(client)
    users, err := asvc.ListUsers(ctx, nil)
    if err != nil {
        log.Fatal(err)
    }
    fmt.Printf("%d user(s)\n", len(*users))
}
```

## Authentication

### Ticket (username/password)

```go
client, err := pve.NewClient(pve.Options{
    Host:      "pve.example.com",
    Username:  "root@pam",
    Password:  "secret",
    AutoLogin: true, // authenticate on first request
})
```

`AutoLogin: true` handles the `Login()` call automatically on the first API
request. Call `Login()` manually when `AutoLogin` is false (the default).

### API token

Tokens use the format `USER@REALM!TOKENID=SECRET`. Pass the full string via
`Options.Token`:

```go
client, err := pve.NewClient(pve.Options{
    Host:  "pve.example.com",
    Token: "root@pam!mytoken=xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx",
})
```

A malformed token string is rejected at construction time.

### Two-factor authentication (TFA)

Register a `TFAHandler` before calling `Login()` to handle TOTP, Yubico, or
WebAuthn challenges:

```go
client.SetTFAHandler(myTFAHandler)
err = client.Login()
```

See `pkg/auth` for the `TFAChallenge` and `TFAResponse` types.

## WebSocket (pkg/websocket)

`pkg/websocket` provides two layers:

- **`Client`** — event-driven WebSocket client for subscribing to PVE push
  events. Supports reconnection, ping/keep-alive, and per-event handlers.

- **`ProxyClient`** — typed helper for obtaining proxy tickets from the PVE
  API and opening the resulting console/terminal WebSocket connections
  (VNC, SPICE, terminal, migration tunnel).

```go
import "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/websocket"

proxy, err := websocket.NewProxyClient(&websocket.ProxyConfig{
    Host:       "pve.example.com",
    Ticket:     ticket,        // PVEAuthCookie value
    CSRFToken:  csrfToken,
    HTTPClient: myHTTPDoer,
})

// Obtain a VNC session ticket for VM 100 on node "pve"
session, err := proxy.VMVNCProxy(ctx, "pve", 100)

// Open the WebSocket
conn, err := proxy.VMVNCConnect(ctx, "pve", 100, session)
defer conn.Close()

// Read/write frames
_, data, err := conn.ReadMessage()
```

Supported proxy methods: `VMVNCProxy`, `VMVNCConnect`, `VMTermProxy`,
`VMTermConnect`, `VMSpiceProxy`, `NodeVNCShell`, `NodeTermShell`,
`NodeSpiceShell`, `LXCVNCProxy`, `LXCVNCConnect`, `LXCTermProxy`,
`LXCTermConnect`, and the migration-tunnel variants.

## Generated API bindings (pkg/api/\*)

The packages under `pkg/api/` expose typed bindings for all 716 PVE 9.3
method-operations. They are generated from `_data/apidoc.json` by `cmd/pvegen` and
**must not be edited by hand** — changes will be lost when `make generate` runs.

| Package | Endpoint root | Notes |
|---|---|---|
| `pkg/api/version` | `/version` | PVE version info |
| `pkg/api/access` | `/access` | Users, roles, ACLs, TFA, tokens |
| `pkg/api/cluster` | `/cluster` | HA, ACME, firewall, replication |
| `pkg/api/clusterstorage` | `/storage` | Cluster-wide storage config |
| `pkg/api/nodes` | `/nodes` | Per-node resources, VMs, containers |
| `pkg/api/pools` | `/pools` | Resource pools |
| `pkg/api/plugins` | `/plugins` | Storage plugin metadata |

Construct a service with the shared client:

```go
import "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/cluster"

csvc := cluster.New(client)
list, err := csvc.ListCluster(ctx)
```

Indexed parameter families (e.g. `net[n]`, `scsi[n]`) are modeled as
`map[int]string` fields and expanded correctly during form encoding.
Path parameters are URL-escaped via `url.PathEscape`.

An array-of-objects response is emitted as `[]json.RawMessage`, so decoding one
means writing the item struct yourself. Do not take the spec's scalar types at
face value when you do: PVE sends numbers as strings and strings as numbers
depending on the endpoint. See [docs/scalars.md](docs/scalars.md) for the
tolerant `client.PVEBool`/`PVEInt`/`PVEFloat` types and the catalogue of fields
whose declared type is wrong.

To regenerate after updating `_data/apidoc.json`:

```bash
make generate
```

To verify the checked-in files match the spec:

```bash
make verify-generated
```

## Proxmox Backup Server bindings (pkg/pbs/\*)

The packages under `pkg/pbs/` expose typed bindings for the Proxmox Backup
Server REST API (353 endpoints), generated by the same `cmd/pvegen` pipeline
from `_data/pbs-apidoc.json` (`--dialect pbs`). PBS shares PVE's wire
conventions but listens on port 8007 and names its credentials
`PBSAPIToken`/`PBSAuthCookie`; `pkg/pbs` provides a preset that applies
those defaults on top of the ordinary `client.Options`:

```go
import (
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs"
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/admin"
)

cli, err := pbs.NewClient(client.Options{
    Host:     "backup.example.com", // port defaults to 8007
    APIToken: "user@pbs!token=secret",
})

stores, err := admin.New(cli).ListDatastore(ctx)
```

| Package | Endpoint root | Notes |
|---|---|---|
| `pkg/pbs/access` | `/access` | Users, tokens, ACLs, realms, TFA |
| `pkg/pbs/admin` | `/admin` | Datastores, GC, prune, sync, verify, traffic control |
| `pkg/pbs/config` | `/config` | Remotes, jobs, notifications, ACME, tape config |
| `pkg/pbs/nodes` | `/nodes` | Node status, tasks, services, disks, network |
| `pkg/pbs/tape` | `/tape` | Tape backup: drives, changers, media, pools |
| `pkg/pbs/status` | `/status` | Datastore usage metrics |
| `pkg/pbs/version`, `pkg/pbs/ping`, `pkg/pbs/pull`, `pkg/pbs/push` | `/version`, `/ping`, `/pull`, `/push` | Version info, liveness, sync in either direction |

The HTTP/2 chunk-stream endpoints (`/backup`, `/reader`) used by
`proxmox-backup-client` for the backup wire protocol are intentionally not
generated — they are not JSON API calls.

## Proxmox Datacenter Manager bindings (pkg/pdm/\*)

The packages under `pkg/pdm/` expose typed bindings for the Proxmox
Datacenter Manager REST API (372 method-operations, PDM 1.2.2), generated by the
same `cmd/pvegen` pipeline from `_data/pdm-apidoc.json` (`--dialect pdm`).
PDM shares PVE's wire conventions but listens on port 8443 and names its
credentials `PDMAPIToken`/`PDMAuthCookie`; `pkg/pdm` provides a preset
that applies those defaults on top of the ordinary `client.Options`:

```go
import (
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pdm"
    "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pdm/version"
)

cli, err := pdm.NewClient(client.Options{
    Host:     "pdm.example.com", // port defaults to 8443
    APIToken: "user@pdm!token=secret",
})

v, err := version.New(cli).Get(ctx)
```

| Package | Endpoint root | Notes |
|---|---|---|
| `pkg/pdm/remotes` | `/remotes` | Managed PVE/PBS remotes: add, probe, tasks |
| `pkg/pdm/resources` | `/resources` | Aggregated cross-remote resource views |
| `pkg/pdm/pve` | `/pve` | Proxied per-remote PVE operations, incl. cross-cluster migration |
| `pkg/pdm/pbs` | `/pbs` | Proxied per-remote PBS operations |
| `pkg/pdm/access` | `/access` | Users, tokens, ACLs, realms, TFA |
| `pkg/pdm/config` | `/config` | PDM configuration: notifications, certificates, metrics |
| `pkg/pdm/nodes` | `/nodes` | PDM host status, services, tasks, network |
| `pkg/pdm/ceph` | `/ceph` | Ceph status across remotes, cluster flags, and OSD in/out |
| `pkg/pdm/sdn` | `/sdn` | SDN/EVPN views |
| `pkg/pdm/subscriptions` | `/subscriptions` | Subscription registry |
| `pkg/pdm/autoinstall` | `/auto-install` | Automated-install answers/config (renamed: hyphen is not a legal Go package name) |
| `pkg/pdm/version`, `pkg/pdm/ping` | `/version`, `/ping` | Version info, liveness |

## Hand-written packages

These packages cover common use cases and are maintained separately from
the generated layer:

- `pkg/api/qemu` — VM lifecycle (create, clone, snapshot, disk management)
- `pkg/api/lxc` — Container lifecycle
- `pkg/api/network` — Node network configuration
- `pkg/api/cloudinit` — Cloud-init configuration
- `pkg/api/storage` — Node-level storage operations
- `pkg/api/tasks` — UPID task polling

## Package layering

The library is organized in three layers:

- **Generated typed bindings** (`pkg/api/version`, `pkg/api/access`,
  `pkg/api/cluster`, `pkg/api/clusterstorage`, `pkg/api/nodes`,
  `pkg/api/pools`, `pkg/api/plugins`) — the primary API. Generated from `_data/apidoc.json`,
  these cover all 716 PVE 9.3 method-operations with full parameter and response
  typing. Use these when you need a specific parameter or response field, or
  compile-time-checked request/response shapes.

- **Hand-written convenience helpers** (`pkg/api/qemu`, `pkg/api/lxc`,
  `pkg/api/network`, `pkg/api/storage`, `pkg/api/tasks`,
  `pkg/api/cloudinit`) — narrower, opinionated wrappers over a subset of the
  same endpoints already covered by `pkg/api/nodes` (and, for storage
  configuration, `pkg/api/clusterstorage`). They trade full typing for a
  smaller surface built around `map[string]interface{}` and purpose-built
  structs, and are a good starting point for common lifecycle operations
  (create, start/stop, clone, snapshot, upload, task-wait).

- **Standalone utilities** (`pkg/pool`, `pkg/batch`, `pkg/stream`,
  `pkg/compatibility`) — opt-in packages not wired into `pkg/client.Client`.
  `pkg/pool` accounts for concurrent use of a single shared `*http.Client`;
  `pkg/batch` runs independent requests concurrently with retry; `pkg/stream`
  reads a response body as a sequence of decoded items; `pkg/compatibility`
  checks feature support against a parsed PVE version. Construct and use each
  directly when its specific behavior is needed.

## Error handling

`pkg/errors` defines sentinel errors for HTTP status classes:

```go
import apierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
import "errors"

_, err := svc.GetUsers(ctx, "root@pam")
if errors.Is(err, apierrors.ErrNotFound) {
    // user does not exist
}
```

Sentinels: `ErrUnauthorized` (401), `ErrForbidden` (403), `ErrNotFound` (404),
`ErrConflict` (409), `ErrServer` (5xx).

## Logging and metrics

Toggle request logging and set retry behavior per call via context helpers:

```go
ctx = client.WithRetries(ctx, 5)
ctx = client.WithRetryDelay(ctx, 300*time.Millisecond)
ctx = client.WithLogging(ctx, true)
```

Export Prometheus-style metrics:

```go
pm := metrics.NewDefaultMetrics()
client.SetMetrics(pm)
http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
    w.Header().Set("Content-Type", "text/plain; version=0.0.4")
    _ = pm.Export(w)
})
```

## Compatibility

Targets Proxmox VE 9.x. The generated bindings are derived from the PVE 9
API documentation schema. Hand-written packages cover common operations
against older PVE releases as well, but are not formally tested against
versions prior to 9.

## Testing

```bash
make check        # lint + vet + staticcheck + tests
make test-race    # tests with race detector enabled
make coverage     # coverage report
```

Integration tests are not yet included in the test suite. The `// +build integration`
convention is reserved for future integration test files that require a live
PVE host.

## Contributing

PRs and issues welcome; see [CONTRIBUTING](CONTRIBUTING.md). Run `make check`
before submitting. Ensure generated files are committed if `_data/apidoc.json`
was changed (`make verify-generated` will flag a mismatch in CI).

## License

Apache License, Version 2.0. See the [LICENSE](LICENSE) and [NOTICE](NOTICE)
files.
