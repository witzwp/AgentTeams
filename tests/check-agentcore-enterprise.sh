#!/usr/bin/env bash
# Conformance gate for the AgentCore enterprise-parity feature set.
# Verifies: CRD manifests exist and are synced to the Helm chart, the Go
# module builds, the RBAC authorizer knows the enterprise resource kinds,
# and the enterprise REST routes + reconcilers are wired.
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$(pwd)"
fail=0

say()  { printf '%s\n' "$*"; }
ok()   { say "ok   - $*"; }
bad()  { say "FAIL - $*"; fail=1; }

# --- 1. CRD manifests present ----------------------------------------------
say "==> enterprise CRD manifests"
for crd in managedagents agentreleases agentendpoints agentsessions \
           agentpools identityproviders mcptoolpolicies agentimages; do
  f="agentteams-controller/config/crd/${crd}.agentteams.io.yaml"
  if [ -f "$f" ]; then ok "config/crd/${crd}.agentteams.io.yaml"; else bad "missing $f"; fi
  hf="helm/agentteams/crds/${crd}.agentteams.io.yaml"
  if [ -f "$hf" ]; then ok "helm/crds/${crd}.agentteams.io.yaml"; else bad "missing $hf"; fi
done

if diff -r agentteams-controller/config/crd/ helm/agentteams/crds/ >/dev/null 2>&1; then
  ok "CRDs in sync (config/crd == helm/crds)"
else
  bad "CRDs out of sync; run 'make sync-crds'"
fi

# --- 2. RBAC authorizer knows the enterprise kinds --------------------------
say "==> RBAC enterprise kinds"
authz="agentteams-controller/internal/auth/authorizer.go"
for kind in managed-agent agent-release agent-endpoint agent-session \
            agent-pool identity-provider mcp-tool-policy agent-image; do
  if grep -q "\"$kind\"" "$authz"; then ok "authorizer kind $kind"; else bad "authorizer missing kind $kind"; fi
done

# --- 3. REST routes wired ----------------------------------------------------
say "==> enterprise REST routes"
http="agentteams-controller/internal/server/http.go"
for route in "/api/v1/managed-agents" "/api/v1/agent-releases" \
             "/api/v1/agent-endpoints" "/api/v1/agent-sessions" \
             "/api/v1/agent-pools" "/api/v1/identity-providers" \
             "/api/v1/mcp-tool-policies" "/api/v1/agent-images" \
             "/api/v1/auth/oidc"; do
  if grep -qF "$route" "$http"; then ok "route $route"; else bad "route not wired: $route"; fi
done

# --- 4. Reconcilers registered ----------------------------------------------
say "==> enterprise reconcilers"
appf="agentteams-controller/internal/app/app.go"
for rec in ManagedAgentReconciler AgentReleaseReconciler AgentEndpointReconciler \
           AgentSessionReconciler AgentPoolReconciler DirectorySyncReconciler \
           AgentImageReconciler; do
  if grep -q "$rec" "$appf"; then ok "registered $rec"; else bad "reconciler not registered: $rec"; fi
done

# --- 5. Go module builds ------------------------------------------------------
say "==> go build"
if (cd agentteams-controller && go build ./...); then
  ok "go build ./..."
else
  bad "go build ./... failed"
fi

if [ "$fail" -ne 0 ]; then
  say "==> enterprise conformance FAILED"
  exit 1
fi
say "==> enterprise conformance OK"
