package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/golang-jwt/jwt/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeSessionIssuer struct {
	calls []issuedSession
	err   error
}

type issuedSession struct {
	humanName string
	username  string
}

func (f *fakeSessionIssuer) IssueSession(_ http.ResponseWriter, human *v1beta1.Human) error {
	f.calls = append(f.calls, issuedSession{humanName: human.Name, username: human.Spec.Username})
	return f.err
}

// fakeIDP is an httptest OIDC provider: discovery doc, JWKS and a token
// endpoint that validates the basic-auth client credential.
type fakeIDP struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	claims jwt.MapClaims
}

func newFakeIDP(t *testing.T, claims jwt.MapClaims) *fakeIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	f := &fakeIDP{key: key, claims: claims}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"issuer":                 f.server.URL,
			"authorization_endpoint": f.server.URL + "/authorize",
			"token_endpoint":         f.server.URL + "/token",
			"jwks_uri":               f.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}),
			}},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if id, secret, ok := r.BasicAuth(); !ok || id != "dashboard" || secret != "topsecret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, f.claims)
		token.Header["kid"] = "k1"
		signed, err := token.SignedString(key)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSON(t, w, map[string]any{"id_token": signed, "token_type": "Bearer"})
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func oidcClaims(issuer string) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss":                issuer,
		"aud":                "dashboard",
		"exp":                now.Add(time.Hour).Unix(),
		"iat":                now.Unix(),
		"sub":                "u-1",
		"preferred_username": "alice@example.com",
		"email":              "alice@example.com",
		"name":               "Alice A",
		"groups":             []string{"engineering"},
	}
}

func newIDPHandlerRig(t *testing.T, idp *fakeIDP, issuer *fakeSessionIssuer, objs ...client.Object) (*IdentityProviderHandler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	h := NewIdentityProviderHandler(c, c, "agentteams", nil, issuer)
	h.newOIDCProvider = func(_ context.Context, idpCR *v1beta1.IdentityProvider) (*auth.OIDCProvider, error) {
		return auth.NewOIDCProvider(idpCR.Spec.Issuer, idpCR.Spec.ClientID, "topsecret", idpCR.Spec.RedirectURL, nil, nil,
			auth.WithDoer(idp.server.Client())), nil
	}
	return h, c
}

func idpCR(name, issuer string) *v1beta1.IdentityProvider {
	return &v1beta1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "agentteams"},
		Spec: v1beta1.IdentityProviderSpec{
			Type:        "oidc",
			Issuer:      issuer,
			ClientID:    "dashboard",
			RedirectURL: "https://app.example.com/api/v1/auth/oidc/callback",
			ClientSecretRef: v1beta1.SecretKeyRef{
				Name: "idp-secret", Key: "client-secret",
			},
		},
	}
}

func idpSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "idp-secret", Namespace: "agentteams"},
		Data:       map[string][]byte{"client-secret": []byte("topsecret")},
	}
}

// loginAndState performs the login redirect dance and returns the state
// cookie + state value from the authorize URL.
func loginAndState(t *testing.T, h *IdentityProviderHandler, idpName string) (*http.Cookie, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/"+idpName+"/login", nil)
	req.SetPathValue("name", idpName)
	h.Login(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("login status = %d, want 302", rec.Code)
	}
	location := rec.Header().Get("Location")
	if !strings.HasPrefix(location, "http") || !strings.Contains(location, "/authorize?") {
		t.Fatalf("unexpected redirect target: %s", location)
	}
	var stateCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == oidcStateCookie {
			stateCookie = c
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly {
		t.Fatalf("state cookie missing or not HttpOnly: %+v", rec.Result().Cookies())
	}
	if stateCookie.MaxAge != 600 {
		t.Fatalf("state cookie MaxAge = %d, want 600", stateCookie.MaxAge)
	}
	q, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	state := q.Query().Get("state")
	if state == "" {
		t.Fatalf("no state in authorize URL: %s", location)
	}
	for _, want := range []string{"response_type=code", "client_id=dashboard", "scope=openid+profile+email"} {
		if !strings.Contains(location, want) {
			t.Fatalf("authorize URL missing %q: %s", want, location)
		}
	}
	return stateCookie, state
}

func TestOIDCLoginRedirect(t *testing.T) {
	idp := newFakeIDP(t, oidcClaims("placeholder"))
	h, _ := newIDPHandlerRig(t, idp, &fakeSessionIssuer{}, idpCR("corp", idp.server.URL), idpSecret())
	loginAndState(t, h, "corp")
}

func TestOIDCCallbackSuccessIssuesSession(t *testing.T) {
	idp := newFakeIDP(t, nil) // claims set below after server exists
	idp.claims = oidcClaims(idp.server.URL)
	issuer := &fakeSessionIssuer{}
	h, c := newIDPHandlerRig(t, idp, issuer, idpCR("corp", idp.server.URL), idpSecret())

	stateCookie, state := loginAndState(t, h, "corp")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?name=corp&code=authcode-1&state="+state, nil)
	req.AddCookie(stateCookie)
	h.Callback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("callback status = %d, want 302 (body=%s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("redirect = %q, want /", loc)
	}
	if len(issuer.calls) != 1 || issuer.calls[0].username != "alice@example.com" {
		t.Fatalf("session not issued for alice: %+v", issuer.calls)
	}

	var human v1beta1.Human
	if err := c.Get(context.Background(), client.ObjectKey{Name: "alice-example-com", Namespace: "agentteams"}, &human); err != nil {
		t.Fatalf("human not provisioned: %v", err)
	}
	if human.Labels[v1beta1.LabelHumanIdentitySource] != "corp" {
		t.Fatalf("identity-source label missing: %+v", human.Labels)
	}
	if human.Spec.Email != "alice@example.com" || human.Spec.DisplayName != "Alice A" || human.Spec.PermissionLevel != 2 {
		t.Fatalf("unexpected human spec: %+v", human.Spec)
	}
	if human.Spec.IdentitySource == nil || human.Spec.IdentitySource.Issuer != idp.server.URL {
		t.Fatalf("identity source not recorded: %+v", human.Spec.IdentitySource)
	}
	if human.Spec.Note == "" {
		t.Fatal("SSO origin note missing")
	}
	// State cookie must be cleared (single-use).
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == oidcStateCookie && ck.MaxAge >= 0 {
			t.Fatalf("state cookie not cleared: %+v", ck)
		}
	}
}

func TestOIDCCallbackStateMismatch(t *testing.T) {
	idp := newFakeIDP(t, nil)
	idp.claims = oidcClaims(idp.server.URL)
	issuer := &fakeSessionIssuer{}
	h, _ := newIDPHandlerRig(t, idp, issuer, idpCR("corp", idp.server.URL), idpSecret())

	stateCookie, _ := loginAndState(t, h, "corp")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?name=corp&code=authcode-1&state=wrong", nil)
	req.AddCookie(stateCookie)
	h.Callback(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if len(issuer.calls) != 0 {
		t.Fatalf("session must not be issued on state mismatch: %+v", issuer.calls)
	}
}

func TestOIDCCallbackMissingCookie(t *testing.T) {
	idp := newFakeIDP(t, nil)
	idp.claims = oidcClaims(idp.server.URL)
	issuer := &fakeSessionIssuer{}
	h, _ := newIDPHandlerRig(t, idp, issuer, idpCR("corp", idp.server.URL), idpSecret())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?name=corp&code=authcode-1&state=s", nil)
	h.Callback(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestOIDCCallbackBadToken(t *testing.T) {
	idp := newFakeIDP(t, nil)
	// Expired token must fail verification.
	claims := oidcClaims(idp.server.URL)
	claims["exp"] = time.Now().Add(-time.Hour).Unix()
	idp.claims = claims
	issuer := &fakeSessionIssuer{}
	h, c := newIDPHandlerRig(t, idp, issuer, idpCR("corp", idp.server.URL), idpSecret())

	stateCookie, state := loginAndState(t, h, "corp")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?name=corp&code=authcode-1&state="+state, nil)
	req.AddCookie(stateCookie)
	h.Callback(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if len(issuer.calls) != 0 {
		t.Fatalf("session must not be issued on token failure: %+v", issuer.calls)
	}
	var humans v1beta1.HumanList
	if err := c.List(context.Background(), &humans, client.InNamespace("agentteams")); err != nil || len(humans.Items) != 0 {
		t.Fatalf("human must not be provisioned on token failure: %v %+v", err, humans.Items)
	}
}

func TestOIDCCallbackSafeNext(t *testing.T) {
	idp := newFakeIDP(t, nil)
	idp.claims = oidcClaims(idp.server.URL)
	h, _ := newIDPHandlerRig(t, idp, &fakeSessionIssuer{}, idpCR("corp", idp.server.URL), idpSecret())

	cases := map[string]string{
		"/dashboard":                 "/dashboard",
		"https://evil.example.com/x": "/",
		"//evil.example.com":         "/",
		"relative/path":              "/",
		"":                           "/",
	}
	for next, want := range cases {
		stateCookie, state := loginAndState(t, h, "corp")
		rec := httptest.NewRecorder()
		target := "/api/v1/auth/oidc/callback?name=corp&code=authcode-1&state=" + state
		if next != "" {
			target += "&next=" + url.QueryEscape(next)
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(stateCookie)
		h.Callback(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("next=%q: status = %d, want 302", next, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != want {
			t.Fatalf("next=%q: redirect = %q, want %q", next, loc, want)
		}
	}
}

func TestOIDCCallbackExistingHumanNotClobbered(t *testing.T) {
	idp := newFakeIDP(t, nil)
	idp.claims = oidcClaims(idp.server.URL)
	existing := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-example-com", Namespace: "agentteams"},
		Spec: v1beta1.HumanSpec{
			Username:        "alice@example.com",
			DisplayName:     "Admin Set Name",
			Email:           "admin-set@example.com",
			PermissionLevel: 1,
		},
	}
	h, c := newIDPHandlerRig(t, idp, &fakeSessionIssuer{}, idpCR("corp", idp.server.URL), idpSecret(), existing)

	stateCookie, state := loginAndState(t, h, "corp")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?name=corp&code=authcode-1&state="+state, nil)
	req.AddCookie(stateCookie)
	h.Callback(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 (body=%s)", rec.Code, rec.Body.String())
	}

	var human v1beta1.Human
	if err := c.Get(context.Background(), client.ObjectKey{Name: "alice-example-com", Namespace: "agentteams"}, &human); err != nil {
		t.Fatal(err)
	}
	if human.Spec.DisplayName != "Admin Set Name" || human.Spec.Email != "admin-set@example.com" || human.Spec.PermissionLevel != 1 {
		t.Fatalf("existing human was clobbered: %+v", human.Spec)
	}
	if human.Labels[v1beta1.LabelHumanIdentitySource] != "corp" {
		t.Fatalf("identity-source label not stamped: %+v", human.Labels)
	}
}

func TestIdentityProviderCRUDValidation(t *testing.T) {
	idp := newFakeIDP(t, nil)
	h, c := newIDPHandlerRig(t, idp, nil, idpSecret())

	create := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/identity-providers", strings.NewReader(body))
		h.Create(rec, req)
		return rec
	}

	valid := `{"name":"corp","spec":{` +
		`"type":"oidc",` +
		`"issuer":"https://idp.example.com",` +
		`"clientID":"dashboard",` +
		`"clientSecretRef":{"name":"idp-secret","key":"client-secret"},` +
		`"redirectURL":"https://app.example.com/cb"}}`
	if rec := create(valid); rec.Code != http.StatusCreated {
		t.Fatalf("valid create: status = %d, body = %s", rec.Code, rec.Body.String())
	}

	badType := strings.Replace(valid, `"type":"oidc"`, `"type":"saml"`, 1)
	if rec := create(badType); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad type: status = %d", rec.Code)
	}

	badIssuer := strings.Replace(valid, `"issuer":"https://idp.example.com"`, `"issuer":"http://idp.example.com"`, 1)
	if rec := create(badIssuer); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad issuer: status = %d", rec.Code)
	}

	missingSecret := strings.Replace(valid, `"clientSecretRef":{"name":"idp-secret","key":"client-secret"}`,
		`"clientSecretRef":{"name":"nope","key":"client-secret"}`, 1)
	if rec := create(missingSecret); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing secret: status = %d", rec.Code)
	}

	missingKey := strings.Replace(valid, `"clientSecretRef":{"name":"idp-secret","key":"client-secret"}`,
		`"clientSecretRef":{"name":"idp-secret","key":"other"}`, 1)
	if rec := create(missingKey); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key: status = %d", rec.Code)
	}

	// Secret value must never appear in error responses.
	if rec := create(missingKey); strings.Contains(rec.Body.String(), "topsecret") {
		t.Fatal("secret value leaked into response")
	}

	// List + Get + Delete round trip.
	rec := httptest.NewRecorder()
	h.List(rec, httptest.NewRequest(http.MethodGet, "/api/v1/identity-providers", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "corp") {
		t.Fatalf("list: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/identity-providers/corp", nil)
	req.SetPathValue("name", "corp")
	h.Get(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: status=%d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/identity-providers/corp", nil)
	req.SetPathValue("name", "corp")
	h.Delete(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: status=%d", rec.Code)
	}
	var idps v1beta1.IdentityProviderList
	if err := c.List(context.Background(), &idps, client.InNamespace("agentteams")); err != nil || len(idps.Items) != 0 {
		t.Fatalf("idp not deleted: %v", err)
	}
}

func TestOIDCCallbackPathValueName(t *testing.T) {
	// The callback also supports {name} from a path route pattern when no
	// query param is present.
	idp := newFakeIDP(t, nil)
	idp.claims = oidcClaims(idp.server.URL)
	issuer := &fakeSessionIssuer{}
	h, _ := newIDPHandlerRig(t, idp, issuer, idpCR("corp", idp.server.URL), idpSecret())

	stateCookie, state := loginAndState(t, h, "corp")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=authcode-1&state="+state, nil)
	req.SetPathValue("name", "corp")
	req.AddCookie(stateCookie)
	h.Callback(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 (body=%s)", rec.Code, rec.Body.String())
	}
}
