package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newAgentSessionHandlerRig(t *testing.T, caller func(*http.Request) (string, bool), objs ...client.Object) (*AgentSessionHandler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.AgentSession{}).
		Build()
	h := NewAgentSessionHandler(c, c, "default", audit.NewClient(nil), caller)
	return h, c
}

func doRequest(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, target, reader)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(req.Context()))
	return rec
}

func sessionAdminCaller(*http.Request) (string, bool)   { return "root", true }
func sessionHumanCaller(*http.Request) (string, bool)   { return "alice", false }
func sessionUnknownCaller(*http.Request) (string, bool) { return "", false }

func TestAgentSessionCreateValidation(t *testing.T) {
	h, _ := newAgentSessionHandlerRig(t, sessionAdminCaller)

	// Neither poolRef nor workerRef.
	rec := doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"owner":{"kind":"Human","name":"alice"}}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no refs: code = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// Both refs.
	rec = doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"owner":{"kind":"Human","name":"alice"},"poolRef":"p","workerRef":"w"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("both refs: code = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// Missing owner kind.
	rec = doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"poolRef":"p"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing owner: code = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func TestAgentSessionCreateDefaultsAndOwnerBinding(t *testing.T) {
	h, c := newAgentSessionHandlerRig(t, sessionHumanCaller)
	rec := doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"owner":{"kind":"Human","name":"mallory"},"poolRef":"support-pool"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}

	var created v1beta1.AgentSession
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.Spec.Owner.Name != "alice" {
		t.Fatalf("owner.name = %q, want rebound to caller %q", created.Spec.Owner.Name, "alice")
	}
	if created.Status.Phase != v1beta1.AgentSessionPhaseActive {
		t.Fatalf("phase = %q, want Active", created.Status.Phase)
	}
	if created.Status.LastActivity == nil {
		t.Fatalf("lastActivity not defaulted on create")
	}
	if created.Namespace != "default" {
		t.Fatalf("namespace = %q, want default", created.Namespace)
	}

	var stored v1beta1.AgentSession
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: created.Name}, &stored); err != nil {
		t.Fatalf("stored session: %v", err)
	}
	if stored.Status.Phase != v1beta1.AgentSessionPhaseActive {
		t.Fatalf("stored phase = %q, want Active", stored.Status.Phase)
	}
}

func TestAgentSessionCreateAdminKeepsRequestedOwner(t *testing.T) {
	h, _ := newAgentSessionHandlerRig(t, sessionAdminCaller)
	rec := doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"owner":{"kind":"Human","name":"bob"},"workerRef":"worker-1"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentSession
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.Spec.Owner.Name != "bob" {
		t.Fatalf("owner.name = %q, want %q (admin may create for others)", created.Spec.Owner.Name, "bob")
	}
}

func TestAgentSessionCreateUnauthenticatedRejected(t *testing.T) {
	h, _ := newAgentSessionHandlerRig(t, sessionUnknownCaller)
	rec := doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"owner":{"kind":"Human","name":"alice"},"poolRef":"p"}}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
}

func TestAgentSessionGetAndNotFound(t *testing.T) {
	existing := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-1", Namespace: "default"},
		Spec: v1beta1.AgentSessionSpec{
			Owner:   v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			PoolRef: "p",
		},
	}
	h, _ := newAgentSessionHandlerRig(t, sessionAdminCaller, existing)

	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent-sessions/sess-1", nil)
	getReq.SetPathValue("name", "sess-1")
	rec := httptest.NewRecorder()
	h.Get(rec, getReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	missingReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent-sessions/nope", nil)
	missingReq.SetPathValue("name", "nope")
	rec = httptest.NewRecorder()
	h.Get(rec, missingReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing get: code = %d, want 404", rec.Code)
	}
}

func TestAgentSessionCloseSemantics(t *testing.T) {
	existing := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-close", Namespace: "default"},
		Spec: v1beta1.AgentSessionSpec{
			Owner:   v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			PoolRef: "p",
		},
		Status: v1beta1.AgentSessionStatus{Phase: v1beta1.AgentSessionPhaseActive},
	}
	h, c := newAgentSessionHandlerRig(t, sessionAdminCaller, existing)

	closeReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent-sessions/sess-close/close", nil)
	closeReq.SetPathValue("name", "sess-close")
	rec := httptest.NewRecorder()
	h.Close(rec, closeReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("close: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	var stored v1beta1.AgentSession
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "sess-close"}, &stored); err != nil {
		t.Fatalf("get after close: %v", err)
	}
	if stored.Status.Phase != v1beta1.AgentSessionPhaseClosed {
		t.Fatalf("phase = %q, want Closed", stored.Status.Phase)
	}

	missingReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent-sessions/nope/close", nil)
	missingReq.SetPathValue("name", "nope")
	rec = httptest.NewRecorder()
	h.Close(rec, missingReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("close missing: code = %d, want 404", rec.Code)
	}
}

func TestAgentSessionUpdateLastActivity(t *testing.T) {
	lastWeek := metav1.NewTime(time.Now().Add(-7 * 24 * time.Hour))
	existing := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-upd", Namespace: "default"},
		Spec: v1beta1.AgentSessionSpec{
			Owner:   v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			PoolRef: "p",
		},
		Status: v1beta1.AgentSessionStatus{Phase: v1beta1.AgentSessionPhaseIdle, LastActivity: &lastWeek},
	}
	h, c := newAgentSessionHandlerRig(t, sessionAdminCaller, existing)

	bump := time.Now().UTC().Truncate(time.Second)
	body, _ := json.Marshal(map[string]any{
		"status": map[string]any{"lastActivity": bump.Format(time.RFC3339)},
	})
	updReq := httptest.NewRequest(http.MethodPut, "/api/v1/agent-sessions/sess-upd", bytes.NewReader(body))
	updReq.SetPathValue("name", "sess-upd")
	rec := httptest.NewRecorder()
	h.Update(rec, updReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	var stored v1beta1.AgentSession
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "sess-upd"}, &stored); err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if stored.Status.LastActivity == nil || !stored.Status.LastActivity.Time.Equal(bump) {
		t.Fatalf("lastActivity = %v, want %v", stored.Status.LastActivity, bump)
	}
	if stored.Status.Phase != v1beta1.AgentSessionPhaseIdle {
		t.Fatalf("phase = %q, want untouched Idle", stored.Status.Phase)
	}

	// A spec update violating the refs invariant is rejected.
	badReq := httptest.NewRequest(http.MethodPut, "/api/v1/agent-sessions/sess-upd",
		bytes.NewReader([]byte(`{"spec":{"owner":{"kind":"Human","name":"alice"}}}`)))
	badReq.SetPathValue("name", "sess-upd")
	rec = httptest.NewRecorder()
	h.Update(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid spec update: code = %d, want 400", rec.Code)
	}
}

func TestAgentSessionDelete(t *testing.T) {
	existing := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-del", Namespace: "default"},
		Spec: v1beta1.AgentSessionSpec{
			Owner:     v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			WorkerRef: "w",
		},
	}
	h, c := newAgentSessionHandlerRig(t, sessionAdminCaller, existing)

	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/agent-sessions/sess-del", nil)
	delReq.SetPathValue("name", "sess-del")
	rec := httptest.NewRecorder()
	h.Delete(rec, delReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var stored v1beta1.AgentSession
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "sess-del"}, &stored); err == nil {
		t.Fatalf("session still present after delete")
	}

	missingReq := httptest.NewRequest(http.MethodDelete, "/api/v1/agent-sessions/nope", nil)
	missingReq.SetPathValue("name", "nope")
	rec = httptest.NewRecorder()
	h.Delete(rec, missingReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing: code = %d, want 404", rec.Code)
	}
}

// TestAgentSessionOwnershipBoundary pins the W8 anti-probing ownership gate:
// a scoped (non-admin) caller can read/update/close/delete only sessions
// owned by their own username; another user's session hides as 404, and
// List filters down to owned entries. Admins see everything.
func TestAgentSessionOwnershipBoundary(t *testing.T) {
	aliceSess := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-alice", Namespace: "default"},
		Spec: v1beta1.AgentSessionSpec{
			Owner:     v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			WorkerRef: "w-1",
		},
	}
	bobSess := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "sess-bob", Namespace: "default"},
		Spec: v1beta1.AgentSessionSpec{
			Owner:     v1beta1.AgentSessionOwner{Kind: "Human", Name: "bob"},
			WorkerRef: "w-1",
		},
	}
	named := func(method, target, name, body string) (*httptest.ResponseRecorder, *http.Request) {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.SetPathValue("name", name)
		return httptest.NewRecorder(), req
	}
	// exec runs a {name} route handler with the path value bound.
	exec := func(h http.HandlerFunc, method, target, name, body string) *httptest.ResponseRecorder {
		rec, req := named(method, target, name, body)
		h(rec, req)
		return rec
	}

	// alice cannot touch bob's session (404, not 403) on any mutation or read.
	h, _ := newAgentSessionHandlerRig(t, sessionHumanCaller, aliceSess, bobSess)
	if rec := exec(h.Get, http.MethodGet, "/api/v1/agent-sessions/sess-bob", "sess-bob", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-owner get: code = %d, want 404", rec.Code)
	}
	if rec := exec(h.Close, http.MethodPost, "/api/v1/agent-sessions/sess-bob/close", "sess-bob", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-owner close: code = %d, want 404", rec.Code)
	}
	if rec := exec(h.Update, http.MethodPut, "/api/v1/agent-sessions/sess-bob", "sess-bob", `{"status":{"phase":"Closed"}}`); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-owner update: code = %d, want 404", rec.Code)
	}
	if rec := exec(h.Delete, http.MethodDelete, "/api/v1/agent-sessions/sess-bob", "sess-bob", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-owner delete: code = %d, want 404", rec.Code)
	}
	// List shows only alice's own session.
	rec := doRequest(t, http.HandlerFunc(h.List), http.MethodGet, "/api/v1/agent-sessions", "")
	var got v1beta1.AgentSessionList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].Name != "sess-alice" {
		t.Fatalf("scoped list = %d items, want only sess-alice", len(got.Items))
	}
	// alice CAN close her own session.
	if rec := exec(h.Close, http.MethodPost, "/api/v1/agent-sessions/sess-alice/close", "sess-alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("own close: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// Admin sees both and can close either.
	adminHandler, _ := newAgentSessionHandlerRig(t, sessionAdminCaller, aliceSess, bobSess)
	rec = doRequest(t, http.HandlerFunc(adminHandler.List), http.MethodGet, "/api/v1/agent-sessions", "")
	var all v1beta1.AgentSessionList
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err == nil && len(all.Items) != 2 {
		t.Fatalf("admin list = %d items, want 2", len(all.Items))
	}
	if rec := exec(adminHandler.Close, http.MethodPost, "/api/v1/agent-sessions/sess-bob/close", "sess-bob", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin close: code = %d, want 200", rec.Code)
	}
}

// TestAgentSessionNonHumanOwnerRejectedForScopedCallers pins the pool-abuse
// fix: a non-admin human cannot open sessions owned by a Worker or
// ManagedAgent (those bypass the ownership filter and would count toward
// AgentPool autoscaling).
func TestAgentSessionNonHumanOwnerRejectedForScopedCallers(t *testing.T) {
	h, _ := newAgentSessionHandlerRig(t, sessionHumanCaller)

	for _, kind := range []string{"Worker", "ManagedAgent"} {
		rec := doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-sessions",
			`{"spec":{"owner":{"kind":"`+kind+`","name":"w-1"},"poolRef":"p"}}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("owner kind %s: code = %d, want 403", kind, rec.Code)
		}
	}
	// Admins may still create agent-owned sessions (platform automation).
	adminHandler, _ := newAgentSessionHandlerRig(t, sessionAdminCaller)
	rec := doRequest(t, http.HandlerFunc(adminHandler.Create), http.MethodPost, "/api/v1/agent-sessions",
		`{"spec":{"owner":{"kind":"Worker","name":"w-1"},"workerRef":"w-1"}}`)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("admin owner-kind Worker: code = %d, want 2xx", rec.Code)
	}
}
