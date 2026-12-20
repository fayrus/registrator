# etcd

Two etcd backends are available depending on your cluster version and requirements.

## etcd:// — recommended

Uses the official etcd v3 gRPC client (`go.etcd.io/etcd/client/v3`). Supports multiple endpoints and TLS. Works with etcd 3.x including 3.6+.

```sh
fayrus/registrator:latest etcd://localhost:2379
```

The modern `etcd://` backend supports `-cleanup` by listing service keys under the configured prefix. Registrator expects keys in the same `<prefix>/<service-name>/<service-id>` layout it writes during registration.

### TTL

With `-ttl`, each service key is attached to an etcd lease of that many seconds. Registration grants the lease; each `-ttl-refresh` tick renews it with a keep-alive and does not rewrite the key, so a service holds one lease. If the lease is unknown (after Registrator restarts) or has already expired, the next refresh or resync grants a new lease and writes the key again. When Registrator stops refreshing, the lease and its key expire after the TTL.

### Multiple endpoints

```sh
docker run -d \
  --name=registrator \
  --net=host \
  --volume=/var/run/docker.sock:/tmp/docker.sock \
  -e ETCD_ENDPOINTS=etcd2:2379,etcd3:2379 \
  fayrus/registrator:latest \
    etcd://etcd1:2379
```

### TLS

```sh
docker run -d \
  --name=registrator \
  --net=host \
  --volume=/var/run/docker.sock:/tmp/docker.sock \
  --volume=/etc/etcd/certs:/etc/etcd/certs \
  -e ETCD_CERT_FILE=/etc/etcd/certs/client.crt \
  -e ETCD_KEY_FILE=/etc/etcd/certs/client.key \
  -e ETCD_CA_CERT_FILE=/etc/etcd/certs/ca.crt \
  fayrus/registrator:latest \
    etcd://etcd1:2379
```

TLS is enabled when any of `ETCD_CERT_FILE`, `ETCD_KEY_FILE` or `ETCD_CA_CERT_FILE` is set:

- **Mutual TLS**: set `ETCD_CERT_FILE` and `ETCD_KEY_FILE` (plus `ETCD_CA_CERT_FILE` for a private CA).
- **Server-authenticated TLS**: set only `ETCD_CA_CERT_FILE` to verify the server without presenting a client certificate.

`ETCD_CERT_FILE` and `ETCD_KEY_FILE` must be set together; setting only one is a startup error. Registrator logs whether TLS is enabled when it connects.

### Environment variables

| Variable | Description |
|----------|-------------|
| `ETCD_ENDPOINTS` | Comma-separated list of additional etcd endpoints |
| `ETCD_CERT_FILE` | Path to client certificate (requires `ETCD_KEY_FILE`) |
| `ETCD_KEY_FILE` | Path to client key (requires `ETCD_CERT_FILE`) |
| `ETCD_CA_CERT_FILE` | Path to CA certificate; enables TLS on its own |

## etcd-legacy:// — legacy

Uses the etcd v2 HTTP API (`coreos/go-etcd`). Requires etcd ≤ 3.5.x with `--enable-v2=true`. Not compatible with etcd 3.6+, which removed the v2 REST API.

```sh
fayrus/registrator:latest etcd-legacy://localhost:2379
```

The legacy `etcd-legacy://` backend supports `-cleanup` by recursively listing service keys under the configured prefix. Registrator expects keys in the same `<prefix>/<service-name>/<service-id>` layout it writes during registration.

`etcd-legacy://` always connects over plain HTTP and does not support TLS. Use `etcd://` if your etcd cluster requires TLS.

Each `etcd-legacy://` request, including reading the response, is limited to 10 seconds, and uses a new connection. The client retries a failed request on each cluster member up to twice, so one call can take longer when several members do not answer.

## Migrating from v9.0.x

The backend URI schemes were renamed in v9.1.0 to eliminate a long-standing naming confusion:

| v9.0.x | v9.1.0+ | etcd API |
|--------|---------|----------|
| `etcd://` | `etcd-legacy://` | HTTP v2 (legacy) |
| `etcd2://` | `etcd://` | gRPC v3 (modern) |

Update your `REGISTRY_URI` or startup command accordingly. Most users running modern etcd should replace `etcd2://` with `etcd://`.
