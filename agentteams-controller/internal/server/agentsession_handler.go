package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AgentSessionHandler serves /api/v1/agent-sessions (AgentCore Session 管理
// parity): CRUD plus POST /api/v1/agent-sessions/{name}/close. Reads go
// through the API reader so freshly written state is visible immediately;
// writes use the cached client with bounded conflict retries.
//
// Authorization note: the route registrations wrap every method in
// RequireAuthz on the "agent-session" kind — humans may create/close their
// own sessions, every other write is admin/manager. Owner binding enforces
// the human half of that policy: a non-admin caller creating a Human-owned
// session gets spec.owner.name rebound to their own username.
type AgentSessionHandler struct {
	client    client.Client
	apiReader client.Reader
	namespace string
	audit     *audit.Client
	// caller resolves the authenticated caller for a request: the canonical
	// username plus whether the caller holds the admin role. ok=false means
	// no usable identity (handlers answer 401). Nil disables the check
	// (internal/test wiring).
	caller func(*http.Request) (username string, ok bool)
	now    func() time.Time
}

// NewAgentSessionHandler builds an AgentSessionHandler. auditClient may be
// nil (audit skipped); caller may be nil (owner binding and the auth check
// disabled — production wiring must always pass it).
func NewAgentSessionHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client, caller func(*http.Request) (username string, ok bool)) *AgentSessionHandler {
	if apiReader == nil {
		apiReader = c
	}
	return &AgentSessionHandler{
		client:    c,
		apiReader: apiReader,
		namespace: namespace,
		audit:     auditClient,
		caller:    caller,
		now:       time.Now,
	}
}

func (h *AgentSessionHandler) key(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: h.namespace, Name: name}
}

// callerIdentity resolves (username, isAdmin) for the request. A nil caller
// func yields ("", true) so internal wiring stays unauthenticated-but-admin.
func (h *AgentSessionHandler) callerIdentity(r *http.Request) (string, bool) {
	if h.caller == nil {
		return "", true
	}
	return h.caller(r)
}

// ownSession reports whether the caller may observe or mutate one session:
// admins/managers see everything; a scoped caller only sessions owned by
// their own username. Cross-owner access is hidden as 404 (W8 anti-probing)
// — the authorizer deliberately allows ActionUpdate for humans so the
// handler, not the middleware, is the real ownership boundary.
func (h *AgentSessionHandler) ownSession(username string, admin bool, s *v1beta1.AgentSession) bool {
	if admin {
		return true
	}
	return s.Spec.Owner.Name != "" && s.Spec.Owner.Name == username
}

func (h *AgentSessionHandler) record(r *http.Request, ev audit.Event) {
	if h.audit == nil {
		return
	}
	h.audit.Record(r.Context(), ev)
}

// List handles GET /api/v1/agent-sessions. Optional query parameter ?pool=
// filters by the agentteams.io/pool label.
func (h *AgentSessionHandler) List(w http.ResponseWriter, r *http.Request) {
	username, admin := h.callerIdentity(r)
	opts := []client.ListOption{client.InNamespace(h.namespace)}
	if pool := r.URL.Query().Get("pool"); pool != "" {
		opts = append(opts, client.MatchingLabels{v1beta1.LabelAgentSessionPool: pool})
	}
	var list v1beta1.AgentSessionList
	if err := h.apiReader.List(r.Context(), &list, opts...); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("list agent sessions: %v", err))
		return
	}
	if !admin {
		// Scoped callers see only their own sessions (W8 anti-probing:
		// out-of-scope entries are filtered out, never 403-probed).
		owned := list.Items[:0]
		for i := range list.Items {
			if h.ownSession(username, false, &list.Items[i]) {
				owned = append(owned, list.Items[i])
			}
		}
		list.Items = owned
	}
	httputil.WriteJSON(w, http.StatusOK, list)
}

// Create handles POST /api/v1/agent-sessions. The body is an AgentSession
// JSON object; spec.owner is mandatory and exactly one of spec.poolRef /
// spec.workerRef must be set. Status defaults to phase=Active with
// lastActivity=now. API users bump lastActivity afterwards via Update
// (status.lastActivity) or the agentteams.io/last-activity annotation.
func (h *AgentSessionHandler) Create(w http.ResponseWriter, r *http.Request) {
	username, admin := h.callerIdentity(r)
	if h.caller != nil && !admin {
		// A non-admin identity must be present to bind the owner below.
		if username == "" {
			httputil.WriteError(w, http.StatusUnauthorized, "an authenticated identity is required")
			return
		}
	}

	var session v1beta1.AgentSession
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&session); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: expected an AgentSession JSON object: %v", err))
		return
	}
	if err := validateAgentSessionRefs(&session.Spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if session.Spec.Owner.Kind == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.owner.kind is required (Human | Worker | ManagedAgent)")
		return
	}
	if !admin && username != "" {
		// Scoped callers may only open sessions as themselves, and only
		// as humans: a Worker/ManagedAgent owner would bypass the
		// ownership boundary and let one human spin up pool sessions that
		// count toward autoscaling (findings: pool cost abuse).
		if session.Spec.Owner.Kind != "Human" {
			httputil.WriteError(w, http.StatusForbidden, "non-admin callers may only open sessions owned by a Human")
			return
		}
		session.Spec.Owner.Name = username
	}
	if session.Name == "" {
		suffix, err := randomHex(4)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "generate session name")
			return
		}
		session.Name = "sess-" + suffix
	}
	session.Namespace = h.namespace
	session.ResourceVersion = ""
	session.UID = ""
	session.Status = v1beta1.AgentSessionStatus{
		Phase:        v1beta1.AgentSessionPhaseActive,
		LastActivity: &metav1.Time{Time: h.now()},
	}

	if err := h.client.Create(r.Context(), &session); err != nil {
		if apierrors.IsAlreadyExists(err) {
			httputil.WriteError(w, http.StatusConflict, fmt.Sprintf("agent session %q already exists", session.Name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("create agent session: %v", err))
		return
	}
	// Best-effort status persist: on a status-subresource cluster the create
	// above drops status, and a conflict here simply lets the reconciler
	// converge the same defaults on its next pass.
	_ = h.client.Status().Update(r.Context(), &session)

	h.record(r, audit.Event{
		Who:    username,
		Role:   auditRole(admin),
		Target: session.Name,
		Action: "agent_session.create",
		Detail: fmt.Sprintf("owner=%s/%s poolRef=%s workerRef=%s", session.Spec.Owner.Kind, session.Spec.Owner.Name, session.Spec.PoolRef, session.Spec.WorkerRef),
	})
	httputil.WriteJSON(w, http.StatusCreated, session)
}

// Get handles GET /api/v1/agent-sessions/{name}.
func (h *AgentSessionHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	username, admin := h.callerIdentity(r)
	var session v1beta1.AgentSession
	if err := h.apiReader.Get(r.Context(), h.key(name), &session); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("get agent session: %v", err))
		return
	}
	if !h.ownSession(username, admin, &session) {
		httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, session)
}

// Update handles PUT /api/v1/agent-sessions/{name}. The body may carry a full
// replacement "spec" and/or a partial "status" (phase, lastActivity) — the
// latter is how callers bump lastActivity and revive Idle sessions:
//
//	{"status": {"lastActivity": "<RFC 3339>"}}
//
// spec edits keep the poolRef/workerRef exactly-one invariant.
func (h *AgentSessionHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	username, admin := h.callerIdentity(r)

	var body struct {
		Spec   *v1beta1.AgentSessionSpec   `json:"spec"`
		Status *v1beta1.AgentSessionStatus `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if body.Spec == nil && body.Status == nil {
		httputil.WriteError(w, http.StatusBadRequest, `empty update: provide "spec" and/or "status"`)
		return
	}

	// Ownership pre-check (W8 anti-probing: cross-owner access hides as 404).
	var existing v1beta1.AgentSession
	if err := h.client.Get(r.Context(), h.key(name), &existing); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("get agent session: %v", err))
		return
	}
	if !h.ownSession(username, admin, &existing) {
		httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
		return
	}

	if body.Spec != nil {
		if err := validateAgentSessionRefs(body.Spec); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var current v1beta1.AgentSession
			if err := h.client.Get(r.Context(), h.key(name), &current); err != nil {
				return err
			}
			current.Spec = *body.Spec
			return h.client.Update(r.Context(), &current)
		}); err != nil {
			if apierrors.IsNotFound(err) {
				httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
				return
			}
			httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("update agent session: %v", err))
			return
		}
	}

	if body.Status != nil {
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var current v1beta1.AgentSession
			if err := h.client.Get(r.Context(), h.key(name), &current); err != nil {
				return err
			}
			if body.Status.Phase != "" {
				current.Status.Phase = body.Status.Phase
			}
			if body.Status.LastActivity != nil {
				current.Status.LastActivity = body.Status.LastActivity
			}
			return h.client.Status().Update(r.Context(), &current)
		}); err != nil {
			if apierrors.IsNotFound(err) {
				httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
				return
			}
			httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("update agent session status: %v", err))
			return
		}
	}

	h.record(r, audit.Event{
		Who:    username,
		Role:   auditRole(admin),
		Target: name,
		Action: "agent_session.update",
	})
	h.writeFresh(w, r, name, http.StatusOK)
}

// Close handles POST /api/v1/agent-sessions/{name}/close: an explicit,
// auditable transition to phase=Closed (closing is never automatic — neither
// the session nor the pool reconciler closes sessions on their own).
func (h *AgentSessionHandler) Close(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	username, admin := h.callerIdentity(r)

	var current v1beta1.AgentSession
	if err := h.client.Get(r.Context(), h.key(name), &current); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("get agent session: %v", err))
		return
	}
	if !h.ownSession(username, admin, &current) {
		httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
		return
	}

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1beta1.AgentSession
		if err := h.client.Get(r.Context(), h.key(name), &current); err != nil {
			return err
		}
		current.Status.Phase = v1beta1.AgentSessionPhaseClosed
		return h.client.Status().Update(r.Context(), &current)
	}); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("close agent session: %v", err))
		return
	}

	h.record(r, audit.Event{
		Who:    username,
		Role:   auditRole(admin),
		Target: name,
		Action: "agent_session.close",
	})
	h.writeFresh(w, r, name, http.StatusOK)
}

// Delete handles DELETE /api/v1/agent-sessions/{name}.
func (h *AgentSessionHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	username, admin := h.callerIdentity(r)

	var session v1beta1.AgentSession
	if err := h.client.Get(r.Context(), h.key(name), &session); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("get agent session: %v", err))
		return
	}
	if !h.ownSession(username, admin, &session) {
		httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent session %q not found", name))
		return
	}
	if err := h.client.Delete(r.Context(), &session); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("delete agent session: %v", err))
		return
	}

	h.record(r, audit.Event{
		Who:    username,
		Role:   auditRole(admin),
		Target: name,
		Action: "agent_session.delete",
	})
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

// writeFresh re-reads the session through the API reader and writes it with
// the given status code.
func (h *AgentSessionHandler) writeFresh(w http.ResponseWriter, r *http.Request, name string, status int) {
	var session v1beta1.AgentSession
	if err := h.apiReader.Get(r.Context(), h.key(name), &session); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("reload agent session: %v", err))
		return
	}
	httputil.WriteJSON(w, status, session)
}

// validateAgentSessionRefs enforces the exactly-one-of poolRef/workerRef
// invariant shared by create and update.
func validateAgentSessionRefs(spec *v1beta1.AgentSessionSpec) error {
	switch {
	case spec.PoolRef == "" && spec.WorkerRef == "":
		return errors.New(`exactly one of spec.poolRef or spec.workerRef must be set`)
	case spec.PoolRef != "" && spec.WorkerRef != "":
		return errors.New(`spec.poolRef and spec.workerRef are mutually exclusive`)
	}
	return nil
}

// auditRole maps the admin flag to the coarse role vocabulary of audit.Event.
func auditRole(admin bool) string {
	if admin {
		return "admin"
	}
	return "human"
}
