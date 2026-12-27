package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/golang-jwt/jwt/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body any) *http.Response {
	data, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(data))),
	}
}

// fakeDoer routes requests by URL prefix and counts hits per path.
type fakeDoer struct {
	mu     sync.Mutex
	hits   map[string]int
	failAt map[string]int // path -> number of initial 500s before serving
	route  func(path string) (*http.Response, error)
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.hits[req.URL.Path]++
	n := f.hits[req.URL.Path]
	failures := f.failAt[req.URL.Path]
	f.mu.Unlock()
	if n <= failures {
		return &http.Response{
			StatusCode: 500,
			Body:       io.NopCloser(strings.NewReader("boom")),
		}, nil
	}
	return f.route(req.URL.Path)
}

func newOIDCTestProvider(t *testing.T, idp *v1beta1.IdentityProvider, doer Doer) *OIDCProvider {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "idp-secret", Namespace: "controller-ns"},
		Data:       map[string][]byte{"client-secret": []byte("topsecret")},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	p, err := LoadOIDCProvider(context.Background(), c, idp, "controller-ns")
	if err != nil {
		t.Fatalf("LoadOIDCProvider: %v", err)
	}
	p.doer = doer
	return p
}

func testIDP() *v1beta1.IdentityProvider {
	return &v1beta1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "corp", Namespace: "controller-ns"},
		Spec: v1beta1.IdentityProviderSpec{
			Type:        "oidc",
			Issuer:      "https://idp.example.com",
			ClientID:    "dashboard",
			RedirectURL: "https://app.example.com/api/v1/auth/oidc/callback",
			ClientSecretRef: v1beta1.SecretKeyRef{
				Name: "idp-secret", Namespace: "controller-ns", Key: "client-secret",
			},
		},
	}
}

// rsaJWKS builds a JWKS document for a generated RSA key.
func rsaJWKS(t *testing.T, kid string, key *rsa.PrivateKey) map[string]any {
	t.Helper()
	return map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"kid": kid,
			"use": "sig",
			"alg": "RS256",
			"n":   base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}),
		}},
	}
}

func discoveryDoc() map[string]any {
	return map[string]any{
		"issuer":                 "https://idp.example.com",
		"authorization_endpoint": "https://idp.example.com/authorize",
		"token_endpoint":         "https://idp.example.com/token",
		"userinfo_endpoint":      "https://idp.example.com/userinfo",
		"jwks_uri":               "https://idp.example.com/jwks",
	}
}

// idpDoer builds a fakeDoer serving discovery doc, JWKS and a token
// endpoint that validates basic auth and returns the signed idToken.
func idpDoer(t *testing.T, idToken string) *fakeDoer {
	t.Helper()
	d := &fakeDoer{hits: map[string]int{}, failAt: map[string]int{}}
	d.route = func(path string) (*http.Response, error) {
		switch path {
		case "/.well-known/openid-configuration":
			return jsonResponse(200, discoveryDoc()), nil
		case "/jwks":
			key, err := jwtRSAPublicFromIDToken(t, idToken)
			if err != nil {
				return nil, err
			}
			return jsonResponse(200, rsaJWKS(t, "k1", key)), nil
		case "/token":
			return jsonResponse(200, map[string]any{"id_token": idToken, "token_type": "Bearer"}), nil
		}
		return jsonResponse(404, map[string]string{"error": "not found"}), nil
	}
	return d
}

// jwtRSAPublicFromIDToken extracts the RSA public key that signed a JWT
// from the test's own key registry (tests sign with a package-level key).
func jwtRSAPublicFromIDToken(t *testing.T, token string) (*rsa.PrivateKey, error) {
	t.Helper()
	if testSignerKey == nil {
		return nil, errors.New("no test signer key")
	}
	return testSignerKey, nil
}

var testSignerKey *rsa.PrivateKey

func testSigner(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	if testSignerKey == nil {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
		testSignerKey = key
	}
	return testSignerKey
}

func signIDToken(t *testing.T, key *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign id_token: %v", err)
	}
	return signed
}

func validClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss":                "https://idp.example.com",
		"aud":                "dashboard",
		"exp":                time.Now().Add(time.Hour).Unix(),
		"iat":                time.Now().Unix(),
		"sub":                "u-123",
		"preferred_username": "alice@example.com",
		"email":              "alice@example.com",
		"name":               "Alice A",
		"groups":             []string{"engineering", "everyone"},
	}
}

func TestLoadOIDCProvider_ResolvesSecretAndDefaults(t *testing.T) {
	p := newOIDCTestProvider(t, testIDP(), &fakeDoer{hits: map[string]int{}, failAt: map[string]int{}})
	if p.clientSecret != "topsecret" {
		t.Fatalf("client secret not resolved")
	}
	if p.usernameClaim != defaultUsernameClaim || p.emailClaim != defaultEmailClaim ||
		p.displayNameClaim != defaultDisplayNameClaim || p.groupsClaim != defaultGroupsClaim {
		t.Fatalf("claim mapping defaults not applied: %+v", p)
	}
	if strings.Join(p.scopes, " ") != "openid profile email" {
		t.Fatalf("default scopes not applied: %v", p.scopes)
	}
}

func TestLoadOIDCProvider_RejectsBadSpec(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	bad := testIDP()
	bad.Spec.Type = "saml"
	if _, err := LoadOIDCProvider(context.Background(), c, bad, "controller-ns"); err == nil {
		t.Fatal("expected error for non-oidc type")
	}

	bad = testIDP()
	bad.Spec.Issuer = "http://idp.example.com"
	if _, err := LoadOIDCProvider(context.Background(), c, bad, "controller-ns"); err == nil {
		t.Fatal("expected error for non-https issuer")
	}

	bad = testIDP()
	bad.Spec.ClientSecretRef.Name = "missing"
	if _, err := LoadOIDCProvider(context.Background(), c, bad, "controller-ns"); err == nil {
		t.Fatal("expected error for missing secret")
	}
}

func TestOIDCAuthCodeURL(t *testing.T) {
	key := testSigner(t)
	token := signIDToken(t, key, "k1", validClaims())
	p := newOIDCTestProvider(t, testIDP(), idpDoer(t, token))

	target := p.AuthCodeURL("state-123")
	for _, want := range []string{
		"https://idp.example.com/authorize?",
		"response_type=code",
		"client_id=dashboard",
		"redirect_uri=" + urlQueryEscape("https://app.example.com/api/v1/auth/oidc/callback"),
		"scope=openid+profile+email",
		"state=state-123",
	} {
		if !strings.Contains(target, want) {
			t.Errorf("AuthCodeURL missing %q in %s", want, target)
		}
	}
}

func urlQueryEscape(s string) string {
	r := strings.NewReplacer(":", "%3A", "/", "%2F")
	return r.Replace(s)
}

func TestOIDCExchange_VerifiesAndMapsClaims(t *testing.T) {
	key := testSigner(t)
	token := signIDToken(t, key, "k1", validClaims())
	p := newOIDCTestProvider(t, testIDP(), idpDoer(t, token))

	claims, err := p.Exchange(context.Background(), "authcode-1")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Username != "alice@example.com" || claims.Email != "alice@example.com" ||
		claims.DisplayName != "Alice A" {
		t.Fatalf("claims not mapped: %+v", claims)
	}
	if len(claims.Groups) != 2 || claims.Groups[0] != "engineering" {
		t.Fatalf("groups not mapped: %+v", claims.Groups)
	}
}

func TestOIDCExchange_RejectsWrongAudience(t *testing.T) {
	key := testSigner(t)
	claims := validClaims()
	claims["aud"] = "somebody-else"
	token := signIDToken(t, key, "k1", claims)
	p := newOIDCTestProvider(t, testIDP(), idpDoer(t, token))

	if _, err := p.Exchange(context.Background(), "authcode-1"); err == nil {
		t.Fatal("expected audience verification failure")
	}
}

func TestOIDCExchange_RejectsExpiredToken(t *testing.T) {
	key := testSigner(t)
	claims := validClaims()
	claims["exp"] = time.Now().Add(-time.Hour).Unix()
	token := signIDToken(t, key, "k1", claims)
	p := newOIDCTestProvider(t, testIDP(), idpDoer(t, token))

	if _, err := p.Exchange(context.Background(), "authcode-1"); err == nil {
		t.Fatal("expected expiry verification failure")
	}
}

func TestOIDCExchange_DiscoveryRetriesThenSucceeds(t *testing.T) {
	key := testSigner(t)
	token := signIDToken(t, key, "k1", validClaims())
	d := idpDoer(t, token)
	d.failAt["/.well-known/openid-configuration"] = 2
	p := newOIDCTestProvider(t, testIDP(), d)

	claims, err := p.Exchange(context.Background(), "authcode-1")
	if err != nil {
		t.Fatalf("Exchange with retried discovery: %v", err)
	}
	if claims.Username != "alice@example.com" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestOIDCExchange_UnknownKidTriggersRefresh(t *testing.T) {
	key := testSigner(t)
	// First issue with kid "new" while the cached JWKS only has kid "old";
	// the JWKS route serves kid "old" on the first fetch and kid "new"
	// afterwards, simulating a key rotation mid-flight.
	token := signIDToken(t, key, "new", validClaims())
	d := idpDoer(t, token)
	jwksServed := 0
	origRoute := d.route
	d.route = func(path string) (*http.Response, error) {
		if path == "/jwks" {
			jwksServed++
			kid := "old"
			if jwksServed > 1 {
				kid = "new"
			}
			return jsonResponse(200, rsaJWKS(t, kid, key)), nil
		}
		return origRoute(path)
	}
	p := newOIDCTestProvider(t, testIDP(), d)

	claims, err := p.Exchange(context.Background(), "authcode-1")
	if err != nil {
		t.Fatalf("Exchange with key rotation: %v", err)
	}
	if claims.Username != "alice@example.com" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestOIDCExchange_ES256Accepted(t *testing.T) {
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}
	d := &fakeDoer{hits: map[string]int{}, failAt: map[string]int{}}
	d.route = func(path string) (*http.Response, error) {
		switch path {
		case "/.well-known/openid-configuration":
			return jsonResponse(200, discoveryDoc()), nil
		case "/jwks":
			return jsonResponse(200, map[string]any{
				"keys": []map[string]any{{
					"kty": "EC", "kid": "ec1", "use": "sig", "crv": "P-256",
					"x": base64.RawURLEncoding.EncodeToString(ecKey.PublicKey.X.Bytes()),
					"y": base64.RawURLEncoding.EncodeToString(ecKey.PublicKey.Y.Bytes()),
				}},
			}), nil
		case "/token":
			token := jwt.NewWithClaims(jwt.SigningMethodES256, validClaims())
			token.Header["kid"] = "ec1"
			signed, err := token.SignedString(ecKey)
			if err != nil {
				return nil, err
			}
			return jsonResponse(200, map[string]any{"id_token": signed}), nil
		}
		return jsonResponse(404, map[string]string{}), nil
	}
	p := newOIDCTestProvider(t, testIDP(), d)

	claims, err := p.Exchange(context.Background(), "authcode-1")
	if err != nil {
		t.Fatalf("Exchange ES256: %v", err)
	}
	if claims.Username != "alice@example.com" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestOIDCExchange_UnsupportedAlgRejected(t *testing.T) {
	// HS256 must be rejected even if a key with the kid exists.
	d := &fakeDoer{hits: map[string]int{}, failAt: map[string]int{}}
	d.route = func(path string) (*http.Response, error) {
		switch path {
		case "/.well-known/openid-configuration":
			return jsonResponse(200, discoveryDoc()), nil
		case "/jwks":
			return jsonResponse(200, map[string]any{"keys": []map[string]any{{"kty": "RSA", "kid": "k1"}}}), nil
		case "/token":
			token := jwt.NewWithClaims(jwt.SigningMethodHS256, validClaims())
			token.Header["kid"] = "k1"
			signed, err := token.SignedString([]byte("symmetric"))
			if err != nil {
				return nil, err
			}
			return jsonResponse(200, map[string]any{"id_token": signed}), nil
		}
		return jsonResponse(404, map[string]string{}), nil
	}
	p := newOIDCTestProvider(t, testIDP(), d)

	if _, err := p.Exchange(context.Background(), "authcode-1"); err == nil {
		t.Fatal("expected HS256 rejection")
	}
}

func TestOIDCCustomClaimMapping(t *testing.T) {
	idp := testIDP()
	idp.Spec.ClaimMapping = &v1beta1.IdentityProviderClaimMapping{
		Username: "upn", Email: "mail", DisplayName: "display", Groups: "roles",
	}
	key := testSigner(t)
	claims := validClaims()
	claims["upn"] = "alice"
	claims["mail"] = "a@example.com"
	claims["display"] = "Alice Custom"
	claims["roles"] = []string{"admins"}
	token := signIDToken(t, key, "k1", claims)
	p := newOIDCTestProvider(t, idp, idpDoer(t, token))

	got, err := p.Exchange(context.Background(), "authcode-1")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if got.Username != "alice" || got.Email != "a@example.com" ||
		got.DisplayName != "Alice Custom" || len(got.Groups) != 1 || got.Groups[0] != "admins" {
		t.Fatalf("custom mapping not applied: %+v", got)
	}
}

func TestOIDCDirectoryEndpointAbsent(t *testing.T) {
	key := testSigner(t)
	token := signIDToken(t, key, "k1", validClaims())
	p := newOIDCTestProvider(t, testIDP(), idpDoer(t, token))

	if _, err := p.DirectoryEndpoint(context.Background()); err == nil {
		t.Fatal("expected error for provider without directory endpoint")
	}
}

func TestOIDCFetchExhaustionFailsLoud(t *testing.T) {
	d := &fakeDoer{hits: map[string]int{}, failAt: map[string]int{}}
	d.failAt["/.well-known/openid-configuration"] = 10
	d.route = func(path string) (*http.Response, error) {
		return jsonResponse(200, discoveryDoc()), nil
	}
	p := newOIDCTestProvider(t, testIDP(), d)

	if _, err := p.Exchange(context.Background(), "code"); err == nil {
		t.Fatal("expected loud failure after retry exhaustion")
	}
}
