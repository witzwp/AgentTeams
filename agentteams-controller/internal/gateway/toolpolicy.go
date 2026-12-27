// Tool-policy evaluation engine (AgentCore "MCP 工具级授权" parity, design doc
// §5). This file is intentionally PURE: it takes typed policy objects and
// returns a decision, with no K8s client, no I/O, and no logging, so both the
// HTTP evaluate endpoint and the gateway tool-list publisher can share it and
// table-driven tests can cover every branch.
package gateway

import (
	"fmt"
	"slices"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

// ToolDecision is the outcome of evaluating one tool call against the
// MCPToolPolicy set. Enforced=false means the policy matched but runs
// audit-only: Allowed still reports what the policy computed, and the caller
// must not block on it (design doc §5: enforce false = 仅审计不拦截).
type ToolDecision struct {
	Allowed       bool   `json:"allowed"`
	MatchedPolicy string `json:"matchedPolicy,omitempty"`
	Enforced      bool   `json:"enforced"`
	Reason        string `json:"reason,omitempty"`
}

// policyAppliesTo reports whether p's subject selector matches the caller:
// either an exact (kind, name) match, or a Team-subject policy whose name is
// the caller's team (a Team policy authorizes every member of that team).
func policyAppliesTo(p *v1beta1.MCPToolPolicy, subjectKind, subjectName, team string) bool {
	if p.Spec.Subject.Kind == subjectKind && p.Spec.Subject.Name == subjectName {
		return true
	}
	return p.Spec.Subject.Kind == v1beta1.MCPToolPolicySubjectTeam && p.Spec.Subject.Name == team
}

// policyEnforced resolves the enforce flag; nil (unset) means enforce (the
// defensive default — audit-only must be chosen explicitly).
func policyEnforced(p *v1beta1.MCPToolPolicy) bool {
	return p.Spec.Enforce == nil || *p.Spec.Enforce
}

// EvaluateToolAccess evaluates one tool call for a subject without a team
// context. It is shorthand for EvaluateToolAccessWithTeam with an empty team
// (Team-subject policies then only match a Team-kind subject whose name is
// the subject name itself).
func EvaluateToolAccess(policies []v1beta1.MCPToolPolicy, subjectKind, subjectName, server, tool string) ToolDecision {
	return EvaluateToolAccessWithTeam(policies, subjectKind, subjectName, "", server, tool)
}

// EvaluateToolAccessWithTeam computes the access decision for (subject, tool)
// on one MCP server. Semantics (design doc §5):
//
//   - Only policies whose spec.server equals server AND whose subject matches
//     — exactly (kind,name), or a Team-subject policy with name == team —
//     are considered.
//   - Deny wins over allow across all matching policies.
//   - Empty allow + empty deny = allow-all for the matching subject.
//   - Empty allow + non-empty deny = deny-listed tools only.
//   - No matching policy → default allow with an empty MatchedPolicy.
//   - enforce=false keeps Allowed as computed but reports Enforced=false so
//     callers record the decision without blocking (audit-only mode).
//
// When several matching policies disagree, the first decisive policy in list
// order names the decision (deterministic: deny scanned first, then allow).
func EvaluateToolAccessWithTeam(policies []v1beta1.MCPToolPolicy, subjectKind, subjectName, team, server, tool string) ToolDecision {
	var firstAllow *v1beta1.MCPToolPolicy
	for i := range policies {
		p := &policies[i]
		if p.Spec.Server != server {
			continue
		}
		if !policyAppliesTo(p, subjectKind, subjectName, team) {
			continue
		}
		// Deny wins over everything; the first deny decides.
		if slices.Contains(p.Spec.Deny, tool) {
			return ToolDecision{
				Allowed:       false,
				MatchedPolicy: p.Name,
				Enforced:      policyEnforced(p),
				Reason:        fmt.Sprintf("tool %q denied by policy %q", tool, p.Name),
			}
		}
		if firstAllow == nil {
			firstAllow = p
		}
	}
	if firstAllow == nil {
		return ToolDecision{
			Allowed:  true,
			Enforced: true,
			Reason:   "no matching policy; default allow",
		}
	}
	// Matching allow policy: an empty allow list means allow-all, otherwise
	// the tool must be listed.
	if len(firstAllow.Spec.Allow) == 0 || slices.Contains(firstAllow.Spec.Allow, tool) {
		return ToolDecision{
			Allowed:       true,
			MatchedPolicy: firstAllow.Name,
			Enforced:      policyEnforced(firstAllow),
			Reason:        fmt.Sprintf("tool %q allowed by policy %q", tool, firstAllow.Name),
		}
	}
	return ToolDecision{
		Allowed:       false,
		MatchedPolicy: firstAllow.Name,
		Enforced:      policyEnforced(firstAllow),
		Reason:        fmt.Sprintf("tool %q not in allow list of policy %q", tool, firstAllow.Name),
	}
}

// FilterTools applies the effective policy decision to a published tool list
// (the gateway enforcement point from design doc §5: filter MCP server tool
// lists at publish time). It returns the tools that remain published and a
// per-tool decision map for the dropped tools. Tools with no matching policy
// or an audit-only (enforce=false) denial stay published: Enforced=false
// decisions never remove a tool, they are recorded for audit only.
func FilterTools(policies []v1beta1.MCPToolPolicy, subjectKind, subjectName, team, server string, tools []string) (kept []string, dropped map[string]ToolDecision) {
	kept = make([]string, 0, len(tools))
	dropped = map[string]ToolDecision{}
	for _, tool := range tools {
		decision := EvaluateToolAccessWithTeam(policies, subjectKind, subjectName, team, server, tool)
		if decision.Allowed || !decision.Enforced {
			kept = append(kept, tool)
			continue
		}
		dropped[tool] = decision
	}
	return kept, dropped
}
