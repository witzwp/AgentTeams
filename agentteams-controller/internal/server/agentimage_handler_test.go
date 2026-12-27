package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func aiServerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add agentteams scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	return scheme
}

func aiHandlerRig(t *testing.T, objs ...client.Object) (*AgentImageHandler, client.Client) {
	t.Helper()
	scheme := aiServerScheme(t)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1beta1.AgentImage{}).
		WithObjects(objs...).
		Build()
	h := NewAgentImageHandler(k8sClient, k8sClient, "default", audit.NewClient(nil),
		func(r *http.Request) string { return "tester" })
	return h, k8sClient
}

func aiSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
	}
}

func aiRequest(t *testing.T, method, target string, body any) *http.Request {
	t.Helper()
	data := []byte{}
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	return httptest.NewRequest(method, target, bytes.NewReader(data))
}

func aiSpecBody(name string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name},
		"spec": map[string]any{
			"source": map[string]any{
				"git": map[string]any{"url": "github.com/acme/agent-img.git", "ref": "main"},
			},
			"push": map[string]any{
				"image":     "registry.example.com/acme/worker-a",
				"secretRef": map[string]any{"name": "registry-cred"},
			},
		},
	}
}

func TestAgentImageCRUD(t *testing.T) {
	h, k8sClient := aiHandlerRig(t, aiSecret("registry-cred"))

	// Create: tag defaults to latest.
	rec := httptest.NewRecorder()
	h.Create(rec, aiRequest(t, http.MethodPost, "/api/v1/agent-images", aiSpecBody("img-1")))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentImage
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Spec.Push.Tag != "latest" {
		t.Fatalf("tag = %q, want default latest", created.Spec.Push.Tag)
	}
	if created.Namespace != "default" {
		t.Fatalf("namespace = %q, want default", created.Namespace)
	}

	// Get (returns whole object incl. status, like the other handlers).
	rec = httptest.NewRecorder()
	req := aiRequest(t, http.MethodGet, "/api/v1/agent-images/img-1", nil)
	req.SetPathValue("name", "img-1")
	h.Get(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Get missing → 404.
	rec = httptest.NewRecorder()
	req = aiRequest(t, http.MethodGet, "/api/v1/agent-images/nope", nil)
	req.SetPathValue("name", "nope")
	h.Get(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get missing: status = %d, want 404", rec.Code)
	}

	// List.
	rec = httptest.NewRecorder()
	h.List(rec, aiRequest(t, http.MethodGet, "/api/v1/agent-images", nil))
	var list v1beta1.AgentImageList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("list: %d items, want 1", len(list.Items))
	}

	// Update: set an explicit tag.
	updateBody := aiSpecBody("img-1")
	updateBody["spec"].(map[string]any)["push"].(map[string]any)["tag"] = "2.0.0"
	rec = httptest.NewRecorder()
	req = aiRequest(t, http.MethodPut, "/api/v1/agent-images/img-1", updateBody)
	req.SetPathValue("name", "img-1")
	h.Update(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var updated v1beta1.AgentImage
	if err := k8sClient.Get(t.Context(), client.ObjectKey{Name: "img-1", Namespace: "default"}, &updated); err != nil {
		t.Fatalf("read updated: %v", err)
	}
	if updated.Spec.Push.Tag != "2.0.0" {
		t.Fatalf("tag after update = %q, want 2.0.0", updated.Spec.Push.Tag)
	}

	// Delete.
	rec = httptest.NewRecorder()
	req = aiRequest(t, http.MethodDelete, "/api/v1/agent-images/img-1", nil)
	req.SetPathValue("name", "img-1")
	h.Delete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.List(rec, aiRequest(t, http.MethodGet, "/api/v1/agent-images", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list after delete: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("list after delete: %d items, want 0", len(list.Items))
	}
}

func TestAgentImageCreateValidation(t *testing.T) {
	h, _ := aiHandlerRig(t, aiSecret("registry-cred"))

	cases := []struct {
		name       string
		body       map[string]any
		wantStatus int
	}{
		{"missing name", map[string]any{"spec": aiSpecBody("x")["spec"]}, http.StatusBadRequest},
		{"missing git url", func() map[string]any {
			b := aiSpecBody("p")
			b["spec"].(map[string]any)["source"] = map[string]any{"git": map[string]any{"url": ""}}
			return b
		}(), http.StatusBadRequest},
		{"missing push image", func() map[string]any {
			b := aiSpecBody("p")
			b["spec"].(map[string]any)["push"].(map[string]any)["image"] = ""
			return b
		}(), http.StatusBadRequest},
		{"missing secret name", func() map[string]any {
			b := aiSpecBody("p")
			b["spec"].(map[string]any)["push"].(map[string]any)["secretRef"] = map[string]any{"name": ""}
			return b
		}(), http.StatusBadRequest},
		{"secret not found", func() map[string]any {
			b := aiSpecBody("p")
			b["spec"].(map[string]any)["push"].(map[string]any)["secretRef"] = map[string]any{"name": "ghost"}
			return b
		}(), http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.Create(rec, aiRequest(t, http.MethodPost, "/api/v1/agent-images", tc.body))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	// No AgentImage may have been persisted by any invalid create.
	rec := httptest.NewRecorder()
	h.List(rec, aiRequest(t, http.MethodGet, "/api/v1/agent-images", nil))
	var list v1beta1.AgentImageList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("invalid creates persisted %d objects", len(list.Items))
	}
}

func TestAgentImageSecretInOtherNamespace(t *testing.T) {
	// Cross-namespace secretRef must be rejected: the build Job mounts the
	// Secret by name in the CR's namespace, so a cross-namespace reference
	// would validate and then hang the pod in CreateContainerConfigError.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "other-cred", Namespace: "registry-ns"},
		Data:       map[string][]byte{".dockerconfigjson": []byte("{}")},
	}
	h, _ := aiHandlerRig(t, secret)
	body := aiSpecBody("img-ns")
	body["spec"].(map[string]any)["push"].(map[string]any)["secretRef"] = map[string]any{"name": "other-cred", "namespace": "registry-ns"}
	rec := httptest.NewRecorder()
	h.Create(rec, aiRequest(t, http.MethodPost, "/api/v1/agent-images", body))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create with cross-namespace secret: status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}
}
