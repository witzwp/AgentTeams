package gateway

import (
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func boolPtr(b bool) *bool { return &b }

// policy is a compact MCPToolPolicy fixture.
func policy(name, kind, subjectName, server string, allow, deny []string, enforce *bool) v1beta1.MCPToolPolicy {
	return v1beta1.MCPToolPolicy{
		Spec: v1beta1.MCPToolPolicySpec{
			Subject: v1beta1.MCPToolPolicySubject{Kind: kind, Name: subjectName},
			Server:  server,
			Allow:   allow,
			Deny:    deny,
			Enforce: enforce,
		},
	}
}

// withName stamps a fixture with its metadata name (kept separate so the
// table reads as the policy spec).
func withName(name string, p v1beta1.MCPToolPolicy) v1beta1.MCPToolPolicy {
	p.Name = name
	return p
}

func TestEvaluateToolAccess(t *testing.T) {
	policies := []v1beta1.MCPToolPolicy{
		withName("w1-github", policy("w1-github", v1beta1.MCPToolPolicySubjectWorker, "worker-1", "github",
			[]string{"create_issue", "list_repos"}, []string{"delete_repo"}, nil)),
		withName("w2-github", policy("w2-github", v1beta1.MCPToolPolicySubjectWorker, "worker-2", "github",
			nil, []string{"force_push"}, boolPtr(true))),
		withName("w3-allowall", policy("w3-allowall", v1beta1.MCPToolPolicySubjectWorker, "worker-3", "github",
			nil, nil, boolPtr(true))),
		withName("t1-github", policy("t1-github", v1beta1.MCPToolPolicySubjectTeam, "team-a", "github",
			[]string{"create_issue"}, nil, boolPtr(true))),
		withName("w4-audit", policy("w4-audit", v1beta1.MCPToolPolicySubjectWorker, "worker-4", "github",
			[]string{"create_issue"}, []string{"delete_repo"}, boolPtr(false))),
		withName("w5-other-server", policy("w5-other-server", v1beta1.MCPToolPolicySubjectWorker, "worker-1", "slack",
			[]string{"post_message"}, nil, boolPtr(true))),
	}

	cases := []struct {
		name         string
		policies     []v1beta1.MCPToolPolicy
		subjectKind  string
		subjectName  string
		team         string
		server       string
		tool         string
		wantAllowed  bool
		wantPolicy   string
		wantEnforced bool
	}{
		{
			name:        "no matching policy defaults allow",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-x", team: "", server: "github", tool: "anything",
			wantAllowed: true, wantPolicy: "", wantEnforced: true,
		},
		{
			name:        "allow-listed tool allowed",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-1", team: "", server: "github", tool: "create_issue",
			wantAllowed: true, wantPolicy: "w1-github", wantEnforced: true,
		},
		{
			name:        "deny wins over allow",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-1", team: "", server: "github", tool: "delete_repo",
			wantAllowed: false, wantPolicy: "w1-github", wantEnforced: true,
		},
		{
			name:        "tool not in allow list blocked",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-1", team: "", server: "github", tool: "list_repos_extra",
			wantAllowed: false, wantPolicy: "w1-github", wantEnforced: true,
		},
		{
			name:        "empty allow and empty deny is allow-all",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-3", team: "", server: "github", tool: "anything_at_all",
			wantAllowed: true, wantPolicy: "w3-allowall", wantEnforced: true,
		},
		{
			name:        "empty allow with deny list blocks only deny-listed tool",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-2", team: "", server: "github", tool: "force_push",
			wantAllowed: false, wantPolicy: "w2-github", wantEnforced: true,
		},
		{
			name:        "empty allow with deny list allows non-listed tool",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-2", team: "", server: "github", tool: "create_issue",
			wantAllowed: true, wantPolicy: "w2-github", wantEnforced: true,
		},
		{
			name:        "team-subject policy applies via team parameter",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-9", team: "team-a", server: "github", tool: "create_issue",
			wantAllowed: true, wantPolicy: "t1-github", wantEnforced: true,
		},
		{
			name:        "team-subject policy blocks non-listed tool for team member",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-9", team: "team-a", server: "github", tool: "delete_repo",
			wantAllowed: false, wantPolicy: "t1-github", wantEnforced: true,
		},
		{
			name:        "team-subject policy does not apply to other team",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-9", team: "team-b", server: "github", tool: "delete_repo",
			wantAllowed: true, wantPolicy: "", wantEnforced: true,
		},
		{
			name:        "team-kind subject matches exact team name without team parameter",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectTeam, subjectName: "team-a", team: "", server: "github", tool: "create_issue",
			wantAllowed: true, wantPolicy: "t1-github", wantEnforced: true,
		},
		{
			name:        "enforce false deny is audit-only",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-4", team: "", server: "github", tool: "delete_repo",
			wantAllowed: false, wantPolicy: "w4-audit", wantEnforced: false,
		},
		{
			name:        "enforce false allow stays allowed but not enforced",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-4", team: "", server: "github", tool: "create_issue",
			wantAllowed: true, wantPolicy: "w4-audit", wantEnforced: false,
		},
		{
			name:        "subject with no policy on that server defaults allow",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-2", team: "", server: "slack", tool: "post_message",
			wantAllowed: true, wantPolicy: "", wantEnforced: true,
		},
		{
			name:        "policy for another subject does not match",
			policies:    policies,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-2", team: "", server: "github", tool: "delete_repo",
			wantAllowed: true, wantPolicy: "w2-github", wantEnforced: true,
		},
		{
			name:        "no policies at all defaults allow",
			policies:    nil,
			subjectKind: v1beta1.MCPToolPolicySubjectWorker, subjectName: "worker-1", team: "", server: "github", tool: "anything",
			wantAllowed: true, wantPolicy: "", wantEnforced: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateToolAccessWithTeam(tc.policies, tc.subjectKind, tc.subjectName, tc.team, tc.server, tc.tool)
			if got.Allowed != tc.wantAllowed {
				t.Errorf("Allowed = %v, want %v (decision: %+v)", got.Allowed, tc.wantAllowed, got)
			}
			if got.MatchedPolicy != tc.wantPolicy {
				t.Errorf("MatchedPolicy = %q, want %q", got.MatchedPolicy, tc.wantPolicy)
			}
			if got.Enforced != tc.wantEnforced {
				t.Errorf("Enforced = %v, want %v", got.Enforced, tc.wantEnforced)
			}
		})
	}
}

func TestEvaluateToolAccessShorthand(t *testing.T) {
	policies := []v1beta1.MCPToolPolicy{
		withName("p1", policy("p1", v1beta1.MCPToolPolicySubjectWorker, "w", "github", []string{"a"}, nil, nil)),
	}
	got := EvaluateToolAccess(policies, v1beta1.MCPToolPolicySubjectWorker, "w", "github", "a")
	if !got.Allowed || got.MatchedPolicy != "p1" {
		t.Fatalf("shorthand mismatch: %+v", got)
	}
}

func TestFilterTools(t *testing.T) {
	policies := []v1beta1.MCPToolPolicy{
		withName("w1", policy("w1", v1beta1.MCPToolPolicySubjectWorker, "worker-1", "github",
			[]string{"create_issue", "list_repos"}, []string{"delete_repo"}, boolPtr(true))),
		withName("w2-audit", policy("w2-audit", v1beta1.MCPToolPolicySubjectWorker, "worker-1", "slack",
			nil, []string{"dangerous"}, boolPtr(false))),
	}
	tools := []string{"create_issue", "list_repos", "delete_repo", "unknown_tool"}

	kept, dropped := FilterTools(policies, v1beta1.MCPToolPolicySubjectWorker, "worker-1", "", "github", tools)
	// w1 carries a non-empty allow list: unlisted tools are dropped along
	// with the denied one.
	wantKept := []string{"create_issue", "list_repos"}
	if len(kept) != len(wantKept) {
		t.Fatalf("kept = %v, want %v", kept, wantKept)
	}
	for i := range wantKept {
		if kept[i] != wantKept[i] {
			t.Fatalf("kept = %v, want %v", kept, wantKept)
		}
	}
	if len(dropped) != 2 {
		t.Fatalf("dropped = %v, want delete_repo and unknown_tool", dropped)
	}
	if dec, ok := dropped["delete_repo"]; !ok || dec.Allowed || dec.MatchedPolicy != "w1" {
		t.Fatalf("delete_repo decision mismatch: %+v", dropped)
	}
	if dec, ok := dropped["unknown_tool"]; !ok || dec.Allowed || dec.MatchedPolicy != "w1" {
		t.Fatalf("unknown_tool decision mismatch: %+v", dropped)
	}

	// Audit-only (enforce=false) denials keep the tool published.
	kept, dropped = FilterTools(policies, v1beta1.MCPToolPolicySubjectWorker, "worker-1", "", "slack", []string{"dangerous", "safe"})
	if len(kept) != 2 {
		t.Fatalf("audit-only filter must keep all tools, kept = %v", kept)
	}
	if len(dropped) != 0 {
		t.Fatalf("audit-only filter must not drop tools, dropped = %v", dropped)
	}
}
