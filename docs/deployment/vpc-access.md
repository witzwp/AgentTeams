# VPC Access — Private Deployment Topology

AgentTeams can be deployed so that every control-plane endpoint is reachable
only from inside an enterprise VPC. All options live under the top-level
`vpcAccess:` chart section and are **opt-in**: with default values the chart
renders exactly the same resources as a standard install, so existing
deployments are unaffected until a flag is flipped.

| Feature | Values | Effect |
|---|---|---|
| Private gateway ingress | `vpcAccess.gateway.privateIngress` | Extra Ingress in front of the Higress gateway, backed by an internal-only LB |
| Internal controller API | `vpcAccess.controller.service.internal` | Extra ClusterIP Service for the controller REST API |
| Internal-only Tuwunel | `vpcAccess.matrix.service.internal` | Extra ClusterIP Service for the Matrix homeserver |
| NetworkPolicy | `vpcAccess.networkPolicy` | Default-deny cross-namespace ingress, same-namespace allow |
| TLS/mTLS override | `vpcAccess.mtls.gatewaySecretName` | Forces one TLS secret across the private ingress hosts |

## Topology

A typical private deployment looks like this:

```
                        ┌─────────────────────── VPC ───────────────────────┐
  corporate network ──▶ │  internal SLB/CLB (intranet address type)         │
  (VPN / Express      │        │                                            │
   Connect / CEN)     │   Ingress: agentteams-gateway-private              │
                        │        │                                            │
                        │   Higress gateway (higress-gateway Service)       │
                        │     ├─▶ controller API  (controller Service)       │
                        │     └─▶ Tuwunel        (tuwunel Service)           │
                        │                                                       │
  in-VPC clients ────▶  │   controller-internal ClusterIP Service             │
                        │   tuwunel-internal    ClusterIP Service             │
                        │   NetworkPolicy: deny cross-namespace ingress       │
                        └───────────────────────────────────────────────────────┘
```

The single public exposure is the Higress gateway (via the private ingress
above), which fronts both the controller API and the Matrix client-server
endpoints. Nothing else needs a public address.

## Private ingress for the gateway

```yaml
vpcAccess:
  gateway:
    privateIngress:
      enabled: true
      className: "alb"            # or your cluster's internal LB ingress class
      annotations:
        # Alibaba Cloud ACK: force an intranet (VPC-internal) ALB/CLB.
        alb.ingress.kubernetes.io/address-type: intranet
        # Generic CLB ingress-class equivalent:
        # service.beta.kubernetes.io/alibaba-cloud-loadbalancer-address-type: "intranet"
      hosts:
        - agentteams.internal.example.com
      tls:
        - hosts:
            - agentteams.internal.example.com
          secretName: gateway-private-tls
```

Notes:

- The ingress points at the `higress-gateway` Service inside the cluster, so
  it requires `gateway.provider=higress` with `gateway.mode=managed`; the
  chart fails the render if `privateIngress.enabled` is set otherwise.
- `hosts` is required when enabled — an internal ingress without a hostname
  is almost always a misconfiguration.
- Pick the `className` and `annotations` for your platform. On Alibaba Cloud
  ACK the usual choices are the ALB ingress class with
  `alb.ingress.kubernetes.io/address-type: intranet`, or the cloud-provider
  CLB annotations on a generic class. On other platforms any ingress
  controller that provisions internal LBs works the same way.

### TLS and mTLS

Normal TLS terminates at the LB or the ingress via `privateIngress.tls`
(secret holding the server certificate).

For enterprise mTLS (client-certificate authentication at the LB), terminate
mTLS at the load balancer and let the ingress carry plain or re-encrypted
TLS to the gateway. `vpcAccess.mtls.gatewaySecretName` is a convenience
override: when set, it forces that single secret as the TLS secret for every
`privateIngress.hosts` entry, ignoring `privateIngress.tls` — useful when a
platform controller (e.g. an ACK ALB with
`alb.ingress.kubernetes.io/ca-cert` client-CA annotation) references one
fixed certificate bundle.

## Internal controller API service

```yaml
vpcAccess:
  controller:
    service:
      internal:
        enabled: true
```

Renders `<release>-controller-internal`, a ClusterIP Service selecting the
same controller pods as the main Service (HTTP API plus the metrics port
when metrics are enabled). It is reachable only from inside the cluster/VPC
— use it for in-VPC automation, CI systems, or ManagedAgent endpoints that
must not transit a public address.

## Tuwunel internal-only service

```yaml
vpcAccess:
  matrix:
    service:
      internal:
        enabled: true
```

The managed Tuwunel Service is headless (`clusterIP: None`). This flag adds
`<release>-tuwunel-internal`, a regular ClusterIP Service on the same pods,
giving in-VPC Matrix clients a stable virtual IP with no external exposure.
It renders only for `matrix.provider=tuwunel` + `matrix.mode=managed`.

## NetworkPolicy

```yaml
vpcAccess:
  networkPolicy:
    enabled: true
    extraIngress:
      - from:
          - namespaceSelector:
              matchLabels:
                kubernetes.io/metadata.name: monitoring
          podSelector:
            matchLabels:
              app.kubernetes.io/name: prometheus
        ports:
          - port: 8080
    extraEgress: []
```

The rendered policy selects **all pods in the release namespace** and:

- **Ingress**: default-deny across namespaces, allow from pods in the same
  namespace (covers controller ↔ Tuwunel ↔ Higress ↔ MinIO ↔ agent pods),
  then append `extraIngress` rules (e.g. letting a monitoring namespace
  scrape the controller metrics port).
- **Egress**: allow-all (AgentTeams needs DNS, LLM/SaaS APIs, object
  storage, and optionally Matrix federation), then append `extraEgress`
  rules. Egress is never denied by default — add your own restrictive
  policies if you need that.

Requires a CNI that enforces NetworkPolicy (Calico, Cilium, Terway on ACK
with policy enabled, …).

## Enterprise IdP connectivity checklist

When you also enable the `IdentityProvider` OIDC feature (see
`docs/design/agentcore-enterprise-features.md`), verify both network paths
**before** going live:

- [ ] **Controller → IdP issuer**: the controller pods must reach the OIDC
      issuer URL (e.g. `https://idp.example.com`) for JWKS key fetch,
      token validation, and directory sync. In a fully private deployment
      this means the issuer is either in-VPC, reachable over VPN/Express
      Connect/CEN, or exposed through an egress allow rule in
      `networkPolicy.extraEgress`.
- [ ] **Users' browsers → IdP issuer and → AgentTeams**: end users resolve
      both the private gateway address (`privateIngress.hosts`) and the IdP
      issuer from their network (corp LAN/VPN). The IdP's
      `redirectURL` (controller `/api/v1/auth/oidc/callback`) must match the
      gateway URL users actually browse to, so issue certificates for that
      hostname from your internal CA if the IdP pins issuers.
- [ ] **Clock sync**: OIDC `exp`/`iat` validation assumes NTP-synced pods
      and IdP; skew breaks login silently.
- [ ] **Group/team mapping smoke test**: after the first directory sync,
      confirm `status.lastSync` advances and a known IdP group maps to the
      expected Team.

## Verifying

`tests/check-vpc-access-helm.sh` renders the chart with defaults (asserting
no new resources appear) and with each `vpcAccess` flag enabled (asserting
the expected resource appears). Run it after any change to these templates.
