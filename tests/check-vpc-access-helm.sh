#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHART="${ROOT_DIR}/helm/agentteams"
COMMON_ARGS=(
    --set credentials.registrationToken=test
    --set credentials.adminPassword=test
    --set credentials.llmApiKey=test
    --set gateway.publicURL=http://localhost:18080
    --set global.imageTag=v9.9.9
)

render="$(mktemp)"
vpc_render="$(mktemp)"
drift_err="$(mktemp)"
trap 'rm -f "${render}" "${vpc_render}" "${drift_err}"' EXIT

helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" > "${render}"

# ---------------------------------------------------------------------------
# Defaults: vpcAccess is fully opt-in, so the default render must NOT contain
# any of the new resources.
# ---------------------------------------------------------------------------

# (Checked via "# Source:" comments so subchart resources cannot false-positive.)
for forbidden in \
    '# Source: agentteams/templates/gateway/private-ingress.yaml' \
    '# Source: agentteams/templates/controller/internal-service.yaml' \
    '# Source: agentteams/templates/matrix/internal-service.yaml' \
    '# Source: agentteams/templates/networkpolicy.yaml' \
    'agentteams-controller-internal' \
    'agentteams-tuwunel-internal' \
    'agentteams-gateway-private' \
    'agentteams-default'
do
    if grep -qF "${forbidden}" "${render}"; then
        echo "FAIL: default render must not contain vpcAccess resources (found): ${forbidden}"
        exit 1
    fi
done
echo "PASS: default render contains no vpcAccess resources"

# ---------------------------------------------------------------------------
# Private gateway ingress
# ---------------------------------------------------------------------------

VPC_ARGS=(
    "${COMMON_ARGS[@]}"
    --set vpcAccess.gateway.privateIngress.enabled=true
    --set vpcAccess.gateway.privateIngress.className=alb
    --set vpcAccess.gateway.privateIngress.hosts[0]=agentteams.internal.example.com
    --set vpcAccess.gateway.privateIngress.annotations.test\\.example/key=value
)
if ! helm template agentteams "${CHART}" "${VPC_ARGS[@]}" > "${vpc_render}"; then
    echo "FAIL: helm template (privateIngress) failed"
    cat "${vpc_render}" || true
    exit 1
fi

grep -qF 'kind: Ingress' "${vpc_render}"
grep -qF 'name: agentteams-gateway-private' "${vpc_render}"
grep -qF 'ingressClassName: alb' "${vpc_render}"
grep -qF 'host: "agentteams.internal.example.com"' "${vpc_render}"
grep -qF 'name: higress-gateway' "${vpc_render}"
grep -qF 'test.example/key: value' "${vpc_render}"
echo "PASS: privateIngress renders an Ingress for the Higress gateway"

# TLS via the mTLS secret override wins over an empty tls list.
helm template agentteams "${CHART}" "${VPC_ARGS[@]}" \
    --set vpcAccess.mtls.gatewaySecretName=gateway-mtls > "${vpc_render}"
grep -qF 'secretName: gateway-mtls' "${vpc_render}"
echo "PASS: mtls.gatewaySecretName renders TLS entries for every private host"

# Without hosts the render must fail loudly.
if helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set vpcAccess.gateway.privateIngress.enabled=true > /dev/null 2> "${drift_err}"; then
    echo "FAIL: privateIngress without hosts must not render"
    exit 1
fi
grep -qF "vpcAccess.gateway.privateIngress.hosts is required" "${drift_err}" || {
    echo "FAIL: privateIngress missing-hosts error is not explicit:"; cat "${drift_err}" || true; exit 1;
}

# Without a managed Higress gateway there is nothing to point the ingress at.
if helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set gateway.provider=ai-gateway \
    --set gateway.higress.enabled=false \
    --set gateway.aiGateway.gatewayId=gw-123 \
    --set gateway.aiGateway.region=cn-hangzhou \
    --set credentialProvider.enabled=true \
    --set credentialProvider.image.repository=example.test/credential-provider \
    --set vpcAccess.gateway.privateIngress.enabled=true > /dev/null 2> "${drift_err}"; then
    echo "FAIL: privateIngress with ai-gateway must not render"
    exit 1
fi
grep -qF "requires gateway.provider=higress" "${drift_err}" || {
    echo "FAIL: privateIngress ai-gateway error is not explicit:"; cat "${drift_err}" || true; exit 1;
}
echo "PASS: privateIngress failure modes fail the render with explicit errors"

# ---------------------------------------------------------------------------
# Internal controller / Tuwunel services
# ---------------------------------------------------------------------------

helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set vpcAccess.controller.service.internal.enabled=true > "${vpc_render}"
grep -qF 'name: agentteams-controller-internal' "${vpc_render}"
grep -qF 'type: ClusterIP' "${vpc_render}"
echo "PASS: controller internal ClusterIP service renders on demand"

helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set vpcAccess.matrix.service.internal.enabled=true > "${vpc_render}"
grep -qF 'name: agentteams-tuwunel-internal' "${vpc_render}"
grep -qF 'type: ClusterIP' "${vpc_render}"
echo "PASS: Tuwunel internal ClusterIP service renders on demand"

# The internal service is Tuwunel-only; existing Matrix must not render it.
helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set matrix.mode=existing \
    --set matrix.appservice.enabled=false \
    --set matrix.internalURL=https://matrix-api.example.test \
    --set matrix.serverName=matrix.example.test \
    --set vpcAccess.matrix.service.internal.enabled=true > "${vpc_render}"
if grep -qF 'agentteams-tuwunel-internal' "${vpc_render}"; then
    echo "FAIL: existing Matrix must not render the Tuwunel internal service"
    exit 1
fi
echo "PASS: existing Matrix does not render the Tuwunel internal service"

# ---------------------------------------------------------------------------
# NetworkPolicy
# ---------------------------------------------------------------------------

helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set vpcAccess.networkPolicy.enabled=true > "${vpc_render}"
grep -qF 'kind: NetworkPolicy' "${vpc_render}"
grep -qF 'name: agentteams-default' "${vpc_render}"
grep -qF -- '- Ingress' "${vpc_render}"
grep -qF -- '- Egress' "${vpc_render}"
grep -qF 'podSelector: {}' "${vpc_render}"
echo "PASS: NetworkPolicy renders with default-deny cross-namespace ingress"

helm template agentteams "${CHART}" "${COMMON_ARGS[@]}" \
    --set vpcAccess.networkPolicy.enabled=true \
    --set-json 'vpcAccess.networkPolicy.extraIngress=[{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"monitoring"}}}]}]' \
    > "${vpc_render}"
grep -qF 'kubernetes.io/metadata.name: monitoring' "${vpc_render}"
echo "PASS: networkPolicy.extraIngress rules are appended"

echo "PASS: all vpcAccess Helm conformance checks succeeded"
