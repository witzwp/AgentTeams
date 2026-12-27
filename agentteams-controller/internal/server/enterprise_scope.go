package server

import (
	"net/http"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// enterpriseListAllowed gates enterprise inventory lists. Admin/manager and
// team leaders read everything (writes stay L1); L2 humans read the
// inventory as part of their team-scoped role; L3 humans (scoped to assigned
// workers only) get nothing here — platform resources like identity-provider
// specs, managed-agent endpoints and registry refs are outside their scope.
// Their window into enterprise state is their own agent-sessions.
func enterpriseListAllowed(w http.ResponseWriter, r *http.Request) bool {
	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && caller.Role == authpkg.RoleHuman && caller.HumanPermissionLevel == 3 {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		return false
	}
	return true
}
