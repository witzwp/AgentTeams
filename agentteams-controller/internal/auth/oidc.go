// Package auth OIDC support: enterprise single-sign-on via an
// IdentityProvider CR. OIDCProvider encapsulates discovery, JWKS
// verification and the authorization-code flow so the dashboard session
// flow (internal/server/identityprovider_handler.go) and the directory
// reconciler (internal/controller/directorysync_controller.go) share one
// implementation.
package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/golang-jwt/jwt/v5"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Doer abstracts net/http.Client so tests can inject a fake transport.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

const (
	// oidcHTTPTimeout bounds every outbound request to the IdP
	// (discovery document, JWKS, token exchange).
	oidcHTTPTimeout = 10 * time.Second
	// oidcMaxAttempts bounds discovery/JWKS fetch retries (guardrail 3:
	// bounded, and exhaustion is an error, never a silent success).
	oidcMaxAttempts = 3
	// jwksCacheTTL is how long fetched signing keys stay cached.
	jwksCacheTTL = time.Hour
	// oidcMaxBody caps response bodies (discovery doc, JWKS, token reply).
	oidcMaxBody = 1 << 20
)

var (
	// oidcFetchBackoffs are the bounded retry delays between discovery /
	// JWKS attempts. Exposed as a package var so tests can shrink them.
	oidcFetchBackoffs = []time.Duration{100 * time.Millisecond, 250 * time.Millisecond}
)

// Default claim mapping fallbacks, applied when the IdentityProvider CR
// does not override a claimMapping entry.
const (
	defaultUsernameClaim    = "preferred_username"
	defaultEmailClaim       = "email"
	defaultDisplayNameClaim = "name"
	defaultGroupsClaim      = "groups"
)

// OIDCClaims is the verified identity of a user who completed the
// authorization-code flow. Raw carries every claim the IdP issued.
type OIDCClaims struct {
	// Username is the platform login name (claimMapping.username,
	// default preferred_username).
	Username string
	// Email is the user's email address, when the IdP issued one.
	Email string
	// DisplayName is the human-readable name, when the IdP issued one.
	DisplayName string
	// Groups are the directory groups the user belongs to.
	Groups []string
	// Raw holds the unmodified claim set for extensions.
	Raw map[string]any
}

// OIDCProvider is a relying-party client for one IdentityProvider CR.
// Discovery and JWKS fetches are lazy and cached; the client secret is
// held in memory only and never logged.
type OIDCProvider struct {
	issuer       string
	clientID     string
	clientSecret string
	redirectURL  string
	scopes       []string

	usernameClaim    string
	emailClaim       string
	displayNameClaim string
	groupsClaim      string

	doer Doer

	mu           sync.Mutex
	discovered   bool
	authURL      string
	tokenURL     string
	userinfoURL  string
	jwksURL      string
	directoryURL string
	keys         map[string]any // kid -> *rsa.PublicKey | *ecdsa.PublicKey
	keysExpiry   time.Time
}

// Option customizes a provider built by NewOIDCProvider.
type Option func(*OIDCProvider)

// WithDoer overrides the HTTP transport (tests inject a fake IdP).
func WithDoer(d Doer) Option {
	return func(p *OIDCProvider) { p.doer = d }
}

// NewOIDCProvider builds a provider from raw configuration without reading
// a K8s Secret. LoadOIDCProvider is the usual entry point; this variant
// exists for integrations that resolve credentials themselves and for
// tests. Claim-mapping and scope defaults match LoadOIDCProvider.
func NewOIDCProvider(issuer, clientID, clientSecret, redirectURL string, scopes []string, claimMapping *v1beta1.IdentityProviderClaimMapping, opts ...Option) *OIDCProvider {
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	p := &OIDCProvider{
		issuer:       strings.TrimSuffix(issuer, "/"),
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURL:  redirectURL,
		scopes:       append([]string(nil), scopes...),
		doer:         &http.Client{Timeout: oidcHTTPTimeout},
		keys:         map[string]any{},
	}
	if claimMapping != nil {
		p.usernameClaim = claimMapping.Username
		p.emailClaim = claimMapping.Email
		p.displayNameClaim = claimMapping.DisplayName
		p.groupsClaim = claimMapping.Groups
	}
	if p.usernameClaim == "" {
		p.usernameClaim = defaultUsernameClaim
	}
	if p.emailClaim == "" {
		p.emailClaim = defaultEmailClaim
	}
	if p.displayNameClaim == "" {
		p.displayNameClaim = defaultDisplayNameClaim
	}
	if p.groupsClaim == "" {
		p.groupsClaim = defaultGroupsClaim
	}
	for _, opt := range opts {
		opt(p)
	}
	if p.doer == nil {
		p.doer = &http.Client{Timeout: oidcHTTPTimeout}
	}
	return p
}

// LoadOIDCProvider builds an OIDCProvider from an IdentityProvider CR,
// resolving the client secret from the referenced K8s Secret. The secret
// is read from ref.Namespace, falling back to controllerNS when the ref
// leaves it empty. The secret value is never logged.
func LoadOIDCProvider(ctx context.Context, c client.Reader, idp *v1beta1.IdentityProvider, controllerNS string) (*OIDCProvider, error) {
	if idp == nil {
		return nil, errors.New("identity provider is nil")
	}
	spec := idp.Spec
	if spec.Type != "oidc" {
		return nil, fmt.Errorf("identity provider %q has unsupported type %q (only oidc is supported)", idp.Name, spec.Type)
	}
	if !strings.HasPrefix(spec.Issuer, "https://") {
		return nil, fmt.Errorf("identity provider %q issuer must be an https URL", idp.Name)
	}

	ref := spec.ClientSecretRef
	if ref.Name == "" || ref.Key == "" {
		return nil, fmt.Errorf("identity provider %q clientSecretRef requires name and key", idp.Name)
	}
	ns := ref.Namespace
	if ns == "" {
		ns = controllerNS
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, &secret); err != nil {
		return nil, fmt.Errorf("resolve clientSecretRef %s/%s: %w", ns, ref.Name, err)
	}
	secretValue, ok := secret.Data[ref.Key]
	if !ok {
		return nil, fmt.Errorf("clientSecretRef %s/%s key %q not found", ns, ref.Name, ref.Key)
	}

	return NewOIDCProvider(spec.Issuer, spec.ClientID, string(secretValue), spec.RedirectURL, spec.Scopes, spec.ClaimMapping), nil
}

// Issuer returns the normalized issuer URL (no trailing slash).
func (p *OIDCProvider) Issuer() string { return p.issuer }

// AuthCodeURL builds the 302 target that starts the authorization-code
// flow. Discovery is performed lazily with a background context.
func (p *OIDCProvider) AuthCodeURL(state string) string {
	ctx, cancel := context.WithTimeout(context.Background(), oidcHTTPTimeout*time.Duration(oidcMaxAttempts))
	defer cancel()
	if err := p.ensureDiscovered(ctx); err != nil {
		// Without discovery there is no authorize endpoint to send the
		// user to; return an invalid URL so the caller's redirect fails
		// visibly instead of bouncing to a guessed host.
		return "about:blank#oidc-discovery-failed"
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", p.clientID)
	q.Set("redirect_uri", p.redirectURL)
	q.Set("scope", strings.Join(p.scopes, " "))
	q.Set("state", state)
	sep := "?"
	if strings.Contains(p.authURL, "?") {
		sep = "&"
	}
	return p.authURL + sep + q.Encode()
}

// Exchange redeems an authorization code at the token endpoint, verifies
// the id_token signature against the provider JWKS (RS256/ES256), and
// validates issuer, audience and expiry. Nonce verification is
// intentionally out of scope for v1.
func (p *OIDCProvider) Exchange(ctx context.Context, code string) (*OIDCClaims, error) {
	if err := p.ensureDiscovered(ctx); err != nil {
		return nil, err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", p.redirectURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(p.clientID, p.clientSecret)

	resp, err := p.doer.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token endpoint: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxBody))
	if err != nil {
		return nil, fmt.Errorf("read token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}

	var tokenReply struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tokenReply); err != nil || tokenReply.IDToken == "" {
		return nil, errors.New("token response did not include an id_token")
	}

	token, err := jwt.Parse(tokenReply.IDToken, p.keyFunc(ctx),
		jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.clientID),
		jwt.WithValidMethods([]string{"RS256", "ES256"}),
	)
	if err != nil {
		return nil, fmt.Errorf("verify id_token: %w", err)
	}
	raw, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("unexpected claims type")
	}
	return mapClaims(p, raw), nil
}

// keyFunc implements jwt.Keyfunc: it resolves the signing key by kid from
// the cached JWKS, refreshing the key set once on an unknown kid.
func (p *OIDCProvider) keyFunc(ctx context.Context) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		key, err := p.lookupKey(ctx, kid)
		if err != nil {
			return nil, err
		}
		switch token.Method.(type) {
		case *jwt.SigningMethodRSA:
			if _, ok := key.(*rsa.PublicKey); !ok {
				return nil, fmt.Errorf("jwks kid %q is not an RSA key", kid)
			}
		case *jwt.SigningMethodECDSA:
			if _, ok := key.(*ecdsa.PublicKey); !ok {
				return nil, fmt.Errorf("jwks kid %q is not an ECDSA key", kid)
			}
		default:
			return nil, fmt.Errorf("unsupported signing method %v", token.Method)
		}
		return key, nil
	}
}

// DirectoryEndpoint returns the provider's directory endpoint when the
// discovery document exposes one (proprietary extension used by some
// enterprise IdPs). Generic OIDC providers return an error: the
// directory reconciler then falls back to the ConfigMap source.
func (p *OIDCProvider) DirectoryEndpoint(ctx context.Context) (string, error) {
	if err := p.ensureDiscovered(ctx); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.directoryURL == "" {
		return "", fmt.Errorf("oidc provider %q does not expose a directory endpoint", p.issuer)
	}
	return p.directoryURL, nil
}

// UserinfoEndpoint returns the discovered userinfo endpoint, or empty.
func (p *OIDCProvider) UserinfoEndpoint(ctx context.Context) string {
	if err := p.ensureDiscovered(ctx); err != nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.userinfoURL
}

// mapClaims applies the claim mapping to raw verified claims.
func mapClaims(p *OIDCProvider, raw jwt.MapClaims) *OIDCClaims {
	claims := &OIDCClaims{Raw: map[string]any(raw)}
	claims.Username, _ = raw[p.usernameClaim].(string)
	claims.Email, _ = raw[p.emailClaim].(string)
	claims.DisplayName, _ = raw[p.displayNameClaim].(string)
	switch g := raw[p.groupsClaim].(type) {
	case []string:
		claims.Groups = g
	case []any:
		for _, item := range g {
			if s, ok := item.(string); ok {
				claims.Groups = append(claims.Groups, s)
			}
		}
	}
	return claims
}

// ensureDiscovered fetches (once) and caches the discovery document.
func (p *OIDCProvider) ensureDiscovered(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.discovered {
		return nil
	}
	docURL := p.issuer + "/.well-known/openid-configuration"
	var doc struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		UserinfoEndpoint      string `json:"userinfo_endpoint"`
		JWKSURI               string `json:"jwks_uri"`
		DirectoryEndpoint     string `json:"directory_endpoint"`
	}
	if err := p.fetchJSON(ctx, docURL, &doc); err != nil {
		return fmt.Errorf("discover %s: %w", docURL, err)
	}
	if doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" || doc.JWKSURI == "" {
		return fmt.Errorf("discovery document %s is missing required endpoints", docURL)
	}
	p.authURL = doc.AuthorizationEndpoint
	p.tokenURL = doc.TokenEndpoint
	p.userinfoURL = doc.UserinfoEndpoint
	p.jwksURL = doc.JWKSURI
	p.directoryURL = doc.DirectoryEndpoint
	p.discovered = true
	return nil
}

// lookupKey returns the cached key for kid. When the kid is unknown (or
// the cache expired) the JWKS is refreshed; a kid that is still unknown
// after a refresh triggers one more forced fetch — this covers key
// rotation where a token signed with the new kid arrives before the 1h
// cache expires.
func (p *OIDCProvider) lookupKey(ctx context.Context, kid string) (any, error) {
	p.mu.Lock()
	if len(p.keys) > 0 && time.Now().Before(p.keysExpiry) {
		if key, ok := p.keys[kid]; ok {
			p.mu.Unlock()
			return key, nil
		}
	}
	p.mu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		if err := p.refreshKeys(ctx); err != nil {
			return nil, err
		}
		p.mu.Lock()
		key, ok := p.keys[kid]
		p.mu.Unlock()
		if ok {
			return key, nil
		}
		// Unknown kid: refresh once more to catch rotation races.
	}
	return nil, fmt.Errorf("no jwks key for kid %q", kid)
}

// refreshKeys fetches and parses the JWKS, replacing the cached key set.
func (p *OIDCProvider) refreshKeys(ctx context.Context) error {
	p.mu.Lock()
	jwksURL := p.jwksURL
	p.mu.Unlock()
	if jwksURL == "" {
		if err := p.ensureDiscovered(ctx); err != nil {
			return err
		}
		p.mu.Lock()
		jwksURL = p.jwksURL
		p.mu.Unlock()
	}

	var doc struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := p.fetchJSON(ctx, jwksURL, &doc); err != nil {
		return fmt.Errorf("fetch jwks %s: %w", jwksURL, err)
	}
	keys := map[string]any{}
	for _, raw := range doc.Keys {
		kid, key, err := parseJWK(raw)
		if err != nil || key == nil {
			continue
		}
		keys[kid] = key
	}
	if len(keys) == 0 {
		return fmt.Errorf("jwks %s contained no usable keys", jwksURL)
	}

	p.mu.Lock()
	p.keys = keys
	p.keysExpiry = time.Now().Add(jwksCacheTTL)
	p.mu.Unlock()
	return nil
}

// fetchJSON GETs url with bounded retries and decodes a JSON body.
func (p *OIDCProvider) fetchJSON(ctx context.Context, url string, out any) error {
	var lastErr error
	for attempt := 0; attempt < oidcMaxAttempts; attempt++ {
		if attempt > 0 {
			delay := oidcFetchBackoffs[attempt-1]
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, oidcHTTPTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
		if err != nil {
			cancel()
			return err
		}
		resp, err := p.doer.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, oidcMaxBody))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			continue
		}
		if err := json.Unmarshal(body, out); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("after %d attempts: %w", oidcMaxAttempts, lastErr)
}

// parseJWK parses one JWKS entry into a crypto public key. Only RSA and
// P-256 EC keys are accepted (matching the RS256/ES256 method policy).
func parseJWK(raw json.RawMessage) (string, any, error) {
	var jwk struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		Use string `json:"use"`
		N   string `json:"n"`
		E   string `json:"e"`
		Crv string `json:"crv"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}
	if err := json.Unmarshal(raw, &jwk); err != nil {
		return "", nil, err
	}
	if jwk.Use != "" && jwk.Use != "sig" {
		return "", nil, nil
	}
	switch jwk.Kty {
	case "RSA":
		n, err := base64.RawURLEncoding.DecodeString(jwk.N)
		if err != nil {
			return "", nil, err
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(jwk.E)
		if err != nil {
			return "", nil, err
		}
		e := 0
		for _, b := range eBytes {
			e = e<<8 + int(b)
		}
		if e == 0 {
			return "", nil, errors.New("invalid RSA exponent")
		}
		return jwk.Kid, &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: e}, nil
	case "EC":
		if jwk.Crv != "P-256" {
			return "", nil, nil
		}
		x, err := base64.RawURLEncoding.DecodeString(jwk.X)
		if err != nil {
			return "", nil, err
		}
		y, err := base64.RawURLEncoding.DecodeString(jwk.Y)
		if err != nil {
			return "", nil, err
		}
		return jwk.Kid, &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(x),
			Y:     new(big.Int).SetBytes(y),
		}, nil
	}
	return "", nil, nil
}
