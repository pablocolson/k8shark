# Namespace isolation

The **Namespaces** view shows observed cross-namespace traffic when
`isolation.enabled` is on. The source is the matrix row, the destination is
the column, and the sortable edge table shows counts, evidence and Cilium
verdicts. Click an edge to inspect the corresponding entries in the List.
The hub only observes traffic and reads Kubernetes inventory; it does not
install, simulate, or change network policy.

## What counts as a crossing

| Path / evidence | What it detects | What it cannot tell you |
|---|---|---|
| `direct` / `namespaces` | Both observed endpoint namespaces are known and differ. Includes captured protocols (including generic TCP/UDP) and Hubble PolicyVerdict/Drop events. | Unresolved endpoints are excluded. Captured traffic and Hubble can both describe the same connection. `DROPPED` can include non-policy drops (`policy.dropReason` gives the reason). |
| `ingress` / `dns` | A pod looks up an inventoried ingress hostname leading to a different namespace. | DNS is intent only. A lookup can fail, be prefetched or refer to split-horizon DNS; a cache hit may produce no query. |
| `ingress` / `http-host` or `tls-sni` | A pod uses an inventoried HTTP Host or cleartext TLS SNI. Case, a trailing dot and an HTTP Host port are normalized. | A hostname is not proof the request reached that ingress or backend. Uncaptured TLS handshakes, ECH, or encrypted HTTP without decryption can hide these signals. |
| `ingress` / `ingress-ip` | A pod addresses a selected controller Service's external or LoadBalancer IP. A host on that entry can identify the destination; without one, the listed routes must resolve to one backend namespace. | A shared address without a hostname cannot identify a backend when several namespaces use it. Load balancers advertised only by hostname and addresses hidden by NAT are not resolved. |
| `ingress` / `forwarded-ip` | HTTP from a selected controller pod to a known backend namespace carries a first-hop `X-Forwarded-For` (or `X-Real-Ip` if absent) that resolves to a pod in another namespace. | Source IP must be preserved in the header. SNAT at an external cloud LB, a proxy first hop, encrypted backend traffic, and host-networked controller pods can hide it. Client-controlled headers can give false attribution; only use this signal as evidence, and configure trusted forwarding headers on ingress. |

An entry can contribute a direct edge and a separate inferred ingress edge.
For example, the observed DNS leg to `kube-system` is distinct from the DNS
hint that a later request might reach `payments` via ingress. Multiple signals
on one entry produce only one observation for the inferred edge, but the
DNS, connection and proxy legs are not correlated or deduplicated across
entries. Do not treat counts as unique requests or completed connections.

Inventory refreshes every 30 seconds; annotations and counters use what was
known at ingest, not a reconstruction after resolver or route changes.
The inventory lists standard service-backed Ingress rules (including
single-label wildcard hosts) and Traefik `IngressRoute`/`IngressRouteTCP`
from current and legacy API groups. It extracts literal positive `Host(...)`
and `HostSNI(...)` matches, including comma-separated arguments, `||`, `&&`
and parentheses. It does not evaluate routing paths, rule priority, negation,
`HostRegexp`, `HostSNIRegexp`, catch-all SNI, overrides, or indirect
`TraefikService` backends. The inventory is cluster-wide: it does not reconcile
ingress classes or associate individual routes with different matching
controller instances. Restrict the controller selector and source types to
your deployment. Ambiguous multi-namespace hosts or IP-only matches are
reported in coverage without a fabricated edge. Missing CRDs and denied
lists are shown in inventory notices; successful lists remain usable.

The `/api/namespaces/flows` endpoint accepts IFL `filter`, half-open
`since`/`until` and `unexpectedOnly=true`. The result reflects one retained
ring snapshot, prioritizes unexpected edges, and returns up to 500 edges.
The matrix shows up to 24 namespaces; the edge table covers the API result.
IFL examples:

```text
crossing.via == direct and crossing.expected == false and policy.verdict == FORWARDED
crossing.src == shop and crossing.dst == payments and crossing.via == ingress
crossing.via == ingress and crossing.signal in ("tls-sni", "forwarded-ip")
```

Crossing predicates apply together to the same edge even when a List entry
has two edges. Predicate fields prefixed `src.` and `dst.` still refer to the
observed network endpoints rather than the inferred original client/backend.

## Roll out in audit mode first

1. Enable the view and Hubble relay. Run a capture during representative
   traffic (including DNS and through-ingress paths). Check inventory errors,
   coverage and ring retention before treating a quiet dashboard as evidence.
2. Configure the **Cilium policy audit mode** supported by your installed
   Cilium version on the rollout scope before introducing the proposed
   namespace-only policy. Verify with a controlled namespace-to-namespace
   check that would-be drops are audited and not enforced. Audit mode can
   also change the handling of other denials, so use a bounded test scope.
3. Use **Policy readiness** to review unexpected direct `FORWARDED` traffic
   and `AUDIT` verdicts. The former are candidates for disruption and the
   latter are would-be drops under the active audited policy; click through
   and check verdict details, direction and matched policies. The view does
   not evaluate the proposed policy or predict its precise effect. Resolve
   unintended dependencies and explicitly allow legitimate ones in the
   actual policy. The k8shark allowlist only affects reporting.
4. Review suspected hairpins separately. Namespace policy sees the
   proxy/backend and client/ingress legs, not the logical client/backend
   path. Removing unneeded public routes or restricting ingress access is a
   separate control. Turn on enforcement gradually, comparing direct
   `DROPPED` and `FORWARDED` verdicts with your expectations.

## Helm and alerts

```yaml
cilium:
  hubble:
    enabled: true
    alwaysOn: true
isolation:
  enabled: true
  allowedNamespaces:
    - dst:kube-system
    - monitoring         # either side
    - src:traefik        # controller's observed backend leg, not the inferred caller
  allowedPairs:
    - "shop->payments"   # directional; applies to direct and inferred paths
  ingress:
    namespace: traefik   # empty searches all namespaces
    selector: app.kubernetes.io/name=traefik
    hostsFromIngress: true
    hostsFromIngressRoute: true
  alerts:
    enabled: true
    additionalLabels:
      release: kube-prometheus-stack # match Prometheus's rule selector
```

The selector must match both the controller Pods and Services. The chart
grants only `get`/`list` on enabled ingress resources; pods and services use
existing read permissions. The default chart and plain manifests do not
enable this feature or grant extra RBAC.

With `alwaysOn`, one gRPC stream remains connected without any viewer or
worker pods. Expect policy verdicts for new connections touching enforced
endpoints (potentially one per new connection cluster-wide once the default
policy is in place, and separate verdicts for ingress/egress); size and monitor
Hubble, the hub and the ring accordingly. Without continuous Hubble or worker
capture, the alert stream may have gaps. **All four hairpin signals require
worker capture.** Always-on Hubble alone will not detect them.

The optional `PrometheusRule` requires the Prometheus Operator CRD and a
scrape of the hub `/metrics` (for example `metrics.serviceMonitor.enabled`
with a matching ServiceMonitor selector). Default warning alerts:

- `K8sharkUnexpectedNamespaceCrossing`: at least two direct observations
  with `expected="false"` in 5 minutes, for 1 minute. Includes drop attempts.
- `K8sharkIngressHairpin`: at least two suspected hairpin observations in
  5 minutes, for 1 minute, whether allowlisted or not. Investigate the
  evidence instead of treating a DNS lookup as proof of a completed bypass.

Both carry `src_namespace` and `dst_namespace` labels. For custom alerts,
use `increase(k8shark_namespace_crossing_total{via="ingress",expected="false"}[5m])`
to focus only on unplanned hairpins. Counters survive ring eviction but reset
on hub restart. The first 1,024 distinct label sets are preserved; later sets
fold into `other`/`other`, with `via` and `expected` retained. Track
`k8shark_namespace_crossing_overflow_total` for lost pair attribution.
