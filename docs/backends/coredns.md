# CoreDNS

The `coredns://` backend writes service records to etcd in [SkyDNS format](https://github.com/skynetservices/skydns) so [CoreDNS](https://coredns.io/) can resolve them via its [`etcd` plugin](https://coredns.io/plugins/etcd/).

## Requirements

- CoreDNS with the `etcd` plugin enabled
- An etcd cluster accessible to both registrator and CoreDNS

## URI format

```
coredns://etcd-host:port/skydns?zone=service.local
```

## Example

```sh
docker run -d \
  --name=registrator \
  --net=host \
  --volume=/var/run/docker.sock:/tmp/docker.sock \
  fayrus/registrator:latest \
    coredns://localhost:2379/skydns?zone=service.local
```

With this setup, a container named `web` will be resolvable at `web.service.local`.

The zone may be written with or without a trailing dot (`service.local.`); without `zone`, `local` is used.

## TTL

With `-ttl`, records use etcd leases and are renewed the same way as with [`etcd://`](etcd.md#ttl): one lease per record, renewed on each `-ttl-refresh` tick without rewriting the record.

## Cleanup

The `coredns://` backend does not currently support `-cleanup`.

CoreDNS records are stored in SkyDNS format, and the backend sanitizes Registrator service IDs so they can be used as DNS labels. Because the original service ID cannot be reconstructed safely from those keys, cleanup ignores CoreDNS registrations.

## TLS

The `coredns://` backend supports the same TLS environment variables as `etcd://`:

| Variable | Description |
|----------|-------------|
| `ETCD_CERT_FILE` | Path to client certificate (requires `ETCD_KEY_FILE`) |
| `ETCD_KEY_FILE` | Path to client key (requires `ETCD_CERT_FILE`) |
| `ETCD_CA_CERT_FILE` | Path to CA certificate; enables TLS on its own |

See [etcd TLS](etcd.md#tls) for the supported combinations.

!!! note
    The SkyDNS2 backend was removed in v8.0.4. The `coredns://` backend is its replacement and is available since v9.0.0.
