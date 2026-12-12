# dynamic-dns-operator

Dynamic DNS, the Kubernetes way. A `DynamicDNSRecord` names a DNS record;
the operator keeps it pointed at the cluster's public IPv4 address, and
moves it when your ISP hands out a new one.

```yaml
apiVersion: dns.imaustink.github.io/v1alpha1
kind: DynamicDNSRecord
metadata:
  name: home
  namespace: external-dns
spec:
  dnsName: home.example.com
  recordTTL: 300
  interval: 5m
```

```console
$ kubectl get ddns -A
NAMESPACE      NAME   DNS NAME           ADDRESS          READY   CHANGED   AGE
external-dns   home   home.example.com   203.0.113.10     True    3d        40d
```

## How it works

- **It learns the address over DNS, not HTTP.** On each interval it asks
  three providers, each at a server that answers with the address the
  query came from:

  | Resolver | Query |
  |---|---|
  | `google` | `TXT o-o.myaddr.l.google.com` at `ns1.google.com` |
  | `opendns` | `A myip.opendns.com` at `resolver1.opendns.com` |
  | `cloudflare` | `TXT whoami.cloudflare` (class `CH`) at `1.1.1.1` |

  Queries go straight to those servers over IPv4 (UDP, TCP if truncated),
  never through the cluster's resolver: a recursive resolver would answer
  with its own address.
- **A quorum decides.** The record changes only when a majority of the
  resolvers (2 of 3 by default) agree. One provider down, or one wrong
  answer, changes nothing.
- **external-dns publishes it.** The operator doesn't talk to a DNS
  provider. It writes an [external-dns](https://github.com/kubernetes-sigs/external-dns)
  `DNSEndpoint` of the same name, next to the record, and owns it. Any
  external-dns provider (Route 53, Cloudflare, Google Cloud DNS, ...)
  then publishes it, and external-dns stays the only writer to your zone.
  Deleting the record deletes the `DNSEndpoint`, and external-dns
  (with `policy: sync`) removes the DNS record.
- **A failed check never takes the record down.** No quorum, or an
  answer that isn't a public address (RFC 1918, CGNAT `100.64.0.0/10`,
  ...), sets `Ready=False` with the reason and leaves the record on its
  last good address. No quorum is retried after a minute.
- **The `DNSEndpoint` is reconciled, not just written.** Edit or delete it
  and the operator puts it back at once, from the address in status,
  without asking the resolvers again.

## Requirements

- external-dns with the `crd` source (`--source=crd`), so it reads
  `DNSEndpoint`s, and its `DNSEndpoint` CRD installed. Put records in a
  namespace it reads.
- Outbound DNS (UDP and TCP 53) from the operator's pod to
  `ns1.google.com`, `resolver1.opendns.com` and `1.1.1.1` (or to the
  resolvers you configure). A network policy or a router that redirects
  port 53 to a local resolver breaks this.
- Pods that reach the internet from the address you want published. Behind
  CGNAT there's no address to publish; the record reports `NotPublic`.

## Install

```sh
helm install dynamic-dns-operator oci://ghcr.io/imaustink/charts/dynamic-dns-operator \
  --namespace dynamic-dns-operator --create-namespace \
  --set 'records[0].name=home,records[0].namespace=external-dns,records[0].dnsName=home.example.com'
```

Or apply `DynamicDNSRecord`s yourself. Chart values: [values.yaml](charts/dynamic-dns-operator/values.yaml)
(`records`, `extraObjects`, `metrics`, resources, scheduling).

## The resource

| Field | Default | |
|---|---|---|
| `spec.dnsName` | (required) | the record to keep on the public address |
| `spec.recordTTL` | `300` | TTL, seconds |
| `spec.interval` | `5m` | how often to ask the resolvers |
| `spec.resolvers` | the three above | `name`, `server` (host or host:port), `query`, `type` (`A` or `TXT`), `class` (`IN` or `CH`) |
| `spec.quorum` | majority | how many resolvers must agree |
| `spec.allowPrivateAddresses` | `false` | publish a non-public answer anyway |
| `spec.endpoint.labels` / `.annotations` | | put on the `DNSEndpoint`, e.g. for an external-dns `--label-filter` |
| `spec.endpoint.providerSpecific` | | passed through to the endpoint, e.g. `external-dns.alpha.kubernetes.io/cloudflare-proxied` |

Status: `address`, `lastChangeTime`, `lastCheckTime`, what each resolver
answered in `resolvers`, the `endpoint` name, and a `Ready` condition with
reason `Published`, `NoQuorum`, `NotPublic`, `EndpointConflict` (a
`DNSEndpoint` of that name exists that the record doesn't own) or
`InvalidSpec`. An address change is also a `Normal AddressChanged` event.

Only IPv4 (`A`) for now.

### Moving an existing record over

If external-dns already publishes the name from another `DNSEndpoint`,
create the `DynamicDNSRecord` first (under a different name than that
`DNSEndpoint`), wait for `Ready=True` with the same address, then remove
the old endpoint. While both exist, external-dns sees the same name and
address twice and changes nothing; the record is never deleted.

## Metrics

With `metrics.enabled` (HTTPS on `:8443`, `metrics.serviceMonitor.enabled`
for the Prometheus Operator):

| Metric | |
|---|---|
| `dynamic_dns_record_ready{namespace,record}` | 1 when the last check reached quorum and the `DNSEndpoint` holds the answer |
| `dynamic_dns_address_changes_total{namespace,record}` | address changes, the first address included |
| `dynamic_dns_lookups_total{namespace,record,resolver,result}` | lookups per resolver, `ok` or `error` |

`metrics.prometheusRule.enabled` adds one alert, `DynamicDNSRecordNotReady`:
a record hasn't been able to follow the address for 30 minutes
(`metrics.prometheusRule.for`). It keeps its last address meanwhile.

## Development

```sh
make test        # unit tests and envtest (controller against a real API server)
make lint        # golangci-lint
make helm-lint   # copies generated CRDs and RBAC into the chart, then lints it
make test-e2e    # throwaway ferry cluster: build, install, publish, repair, clean up
DDNS_LIVE=1 go test ./internal/publicip -run TestLive -v   # ask the real resolvers
```

`make test-e2e` needs [ferry](https://github.com/imaustink/ferry) (macOS,
Apple silicon) and outbound DNS. After changing the API or RBAC markers,
run `make helm-sync` and commit `charts/`.

Releasing: push a `vX.Y.Z` tag. The release workflow builds the image
(`ghcr.io/imaustink/dynamic-dns-operator`, amd64 and arm64) and pushes the
chart to `oci://ghcr.io/imaustink/charts/dynamic-dns-operator`.

## License

Apache 2.0. See [LICENSE](LICENSE).
