// OIDC SSO handler: exposes per-IdentityProvider login/callback endpoints
// that plug enterprise single sign-on into the dashboard session flow.
//
// Session integration: the dashboard authenticates API calls with a
// Matrix access token validated by auth.MatrixTokenAuthenticator
// (internal/auth/matrix_authenticator.go); there is no cookie-issuing
// endpoint today, and Matrix tokens for Humans are issued through the
// provisioner (see CredentialsHandler.RefreshMatrixToken →
// provisioner.ForceRefreshMatrixToken in credentials_handler.go). The
// SessionIssuer interface below is the seam: at integration time, wire it
// to whichever of those mechanisms the dashboard adopts for SSO sessions
// (issue a Matrix token and set it as the dashboard bearer cookie, or a
// future signed session cookie validated by the auth middleware).
package server

import (
	"fmt"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// oidcStateCookie carries the login state until the callback returns.
	// Format: "<idp-name>|<state>".
	oidcStateCookie = "agentteams_oidc_state"
	// oidcStateCookieTTL bounds state validity (10 minutes).
	oidcStateCookieTTL = 10 * time.Minute

	// oidcHumanPermissionLevel is assigned to Humans provisioned by OIDC
	// login: 2 = team scope (IdP groups map to teams via directory sync).
	oidcHumanPermissionLevel = 2
)

// SessionIssuer issues a dashboard session after a successful OIDC login.
// See the package comment for the integration target.
type SessionIssuer interface {
	// IssueSession establishes the dashboard session for the upserted
	// Human (e.g. sets the session cookie). The issuer derives the SSO
	// Matrix identity from human.Spec.IdentitySource.
	IssueSession(w http.ResponseWriter, human *v1beta1.Human) error
}

// IdentityProviderHandler serves CRUD for IdentityProvider CRs plus the
// OIDC login/callback flow.
type IdentityProviderHandler struct {
	client        client.Client
	apiReader     client.Reader
	namespace     string
	auditClient   *audit.Client
	sessionIssuer SessionIssuer

	// newOIDCProvider builds the RP client for a CR (tests inject a fake
	// IdP here). Defaults to auth.LoadOIDCProvider.
	newOIDCProvider func(ctx context.Context, idp *v1beta1.IdentityProvider) (*auth.OIDCProvider, error)
}

// NewIdentityProviderHandler creates the handler. apiReader resolves the
// clientSecretRef against the API server (uncached); the secret value is
// verified to exist but never read into responses or logs.
func NewIdentityProviderHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client, sessionIssuer SessionIssuer) *IdentityProviderHandler {
	if apiReader == nil {
		apiReader = c
	}
	h := &IdentityProviderHandler{
		client:        c,
		apiReader:     apiReader,
		namespace:     namespace,
		auditClient:   auditClient,
		sessionIssuer: sessionIssuer,
	}
	h.newOIDCProvider = func(ctx context.Context, idp *v1beta1.IdentityProvider) (*auth.OIDCProvider, error) {
		return auth.LoadOIDCProvider(ctx, h.apiReader, idp, h.namespace)
	}
	return h
}

// List handles GET /api/v1/identity-providers.
func (h *IdentityProviderHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.IdentityProviderList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list identity providers", err)
		return
	}
	if list.Items == nil {
		list.Items = []v1beta1.IdentityProvider{}
	}
	httputil.WriteJSON(w, http.StatusOK, list.Items)
}

// Get handles GET /api/v1/identity-providers/{name}.
func (h *IdentityProviderHandler) Get(w http.ResponseWriter, r *http.Request) {
	idp, ok := h.getByName(w, r)
	if !ok {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, idp)
}

// Create handles POST /api/v1/identity-providers.
func (h *IdentityProviderHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string                       `json:"name"`
		Spec v1beta1.IdentityProviderSpec `json:"spec"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	if err := h.validateSpec(r.Context(), &req.Spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	idp := &v1beta1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: req.Name, Namespace: h.namespace},
		Spec:       req.Spec,
	}
	if err := h.client.Create(r.Context(), idp); err != nil {
		writeK8sError(w, "create identity provider", err)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, idp)
}

// Update handles PUT /api/v1/identity-providers/{name}.
func (h *IdentityProviderHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	var spec v1beta1.IdentityProviderSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if err := h.validateSpec(r.Context(), &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	var idp v1beta1.IdentityProvider
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &idp); err != nil {
		writeK8sError(w, "get identity provider", err)
		return
	}
	idp.Spec = spec
	if err := h.client.Update(r.Context(), &idp); err != nil {
		writeK8sError(w, "update identity provider", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, &idp)
}

// Delete handles DELETE /api/v1/identity-providers/{name}.
func (h *IdentityProviderHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	var idp v1beta1.IdentityProvider
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &idp); err != nil {
		writeK8sError(w, "get identity provider", err)
		return
	}
	if err := h.client.Delete(r.Context(), &idp); err != nil {
		writeK8sError(w, "delete identity provider", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Login handles GET /api/v1/auth/oidc/{name}/login: it stores a random
// state in a short-lived HttpOnly cookie and redirects the browser to the
// IdP authorization endpoint.
func (h *IdentityProviderHandler) Login(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "identity provider name is required")
		return
	}
	idp, ok := h.getByName(w, r)
	if !ok {
		return
	}
	provider, err := h.newOIDCProvider(r.Context(), idp)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "identity provider is not usable: "+err.Error())
		return
	}

	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "generate state")
		return
	}
	state := hex.EncodeToString(stateBytes)

	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    name + "|" + state,
		Path:     "/",
		MaxAge:   int(oidcStateCookieTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})
	http.Redirect(w, r, provider.AuthCodeURL(state), http.StatusFound)
}

// Callback handles GET /api/v1/auth/oidc/callback?name={idp}. It verifies
// the state cookie, exchanges the code, upserts the Human CR and issues
// the dashboard session via SessionIssuer.
func (h *IdentityProviderHandler) Callback(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" {
		// Alternate wiring: the route pattern may carry {name}.
		name = r.PathValue("name")
	}
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "identity provider name is required")
		return
	}

	cookie, err := r.Cookie(oidcStateCookie)
	if err != nil || !validStateCookie(cookie, name, r.URL.Query().Get("state")) {
		h.auditLogin(r.Context(), name, "unknown", "oidc.login.failure", "state mismatch")
		httputil.WriteError(w, http.StatusBadRequest, "invalid or expired OIDC state")
		return
	}
	// The state is single-use: clear the cookie before proceeding.
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})

	// Resolve the CR with the already-validated name (which may come from
	// the query param rather than a path value).
	idp := &v1beta1.IdentityProvider{}
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, idp); err != nil {
		writeK8sError(w, "get identity provider", err)
		return
	}
	provider, err := h.newOIDCProvider(r.Context(), idp)
	if err != nil {
		h.auditLogin(r.Context(), name, "unknown", "oidc.login.failure", "provider unusable")
		httputil.WriteError(w, http.StatusBadGateway, "identity provider is not usable: "+err.Error())
		return
	}

	claims, err := provider.Exchange(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		h.auditLogin(r.Context(), name, "unknown", "oidc.login.failure", "token exchange failed")
		httputil.WriteError(w, http.StatusUnauthorized, "OIDC token exchange failed: "+err.Error())
		return
	}
	if claims.Username == "" {
		h.auditLogin(r.Context(), name, "unknown", "oidc.login.failure", "no username claim")
		httputil.WriteError(w, http.StatusUnauthorized, "OIDC response did not include a username claim")
		return
	}

	human, err := h.upsertHuman(r.Context(), idp, claims)
	if err != nil {
		h.auditLogin(r.Context(), name, claims.Username, "oidc.login.failure", "human upsert failed")
		httputil.WriteError(w, http.StatusInternalServerError, "provision human: "+err.Error())
		return
	}

	if h.sessionIssuer != nil {
		if err := h.sessionIssuer.IssueSession(w, human); err != nil {
			h.auditLogin(r.Context(), name, claims.Username, "oidc.login.failure", "session issue failed")
			httputil.WriteError(w, http.StatusInternalServerError, "issue session: "+err.Error())
			return
		}
	}

	h.auditLogin(r.Context(), name, claims.Username, "oidc.login.success", "")
	http.Redirect(w, r, safeNext(r), http.StatusFound)
}

// getByName loads the named CR or writes the error response; the boolean
// reports success.
func (h *IdentityProviderHandler) getByName(w http.ResponseWriter, r *http.Request) (*v1beta1.IdentityProvider, bool) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "identity provider name is required")
		return nil, false
	}
	var idp v1beta1.IdentityProvider
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &idp); err != nil {
		writeK8sError(w, "get identity provider", err)
		return nil, false
	}
	return &idp, true
}

// validateSpec enforces the v1 invariants and resolves the client secret
// reference (existence only — the value is never logged).
func (h *IdentityProviderHandler) validateSpec(ctx context.Context, spec *v1beta1.IdentityProviderSpec) error {
	if spec.Type != "oidc" {
		return errors.New(`spec.type must be "oidc"`)
	}
	if !strings.HasPrefix(spec.Issuer, "https://") {
		return errors.New("spec.issuer must be an https URL")
	}
	if spec.ClientID == "" {
		return errors.New("spec.clientID is required")
	}
	if spec.RedirectURL == "" {
		return errors.New("spec.redirectURL is required")
	}
	ref := spec.ClientSecretRef
	if ref.Name == "" || ref.Key == "" {
		return errors.New("spec.clientSecretRef requires name and key")
	}
	ns := ref.Namespace
	if ns == "" {
		ns = h.namespace
	}
	var secret corev1.Secret
	if err := h.apiReader.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return errors.New("spec.clientSecretRef does not resolve to an existing Secret")
		}
		return errors.New("resolve spec.clientSecretRef: " + err.Error())
	}
	if _, ok := secret.Data[ref.Key]; !ok {
		return errors.New("spec.clientSecretRef key not found in the referenced Secret")
	}
	return nil
}

// upsertHuman creates (or minimally reconciles) the Human CR behind an
// OIDC login. The Matrix user/room provisioning stays with the existing
// HumanReconciler flow; the note records the SSO origin.
func (h *IdentityProviderHandler) upsertHuman(ctx context.Context, idp *v1beta1.IdentityProvider, claims *auth.OIDCClaims) (*v1beta1.Human, error) {
	name := oidcHumanName(claims.Username)
	subject := claims.Email
	if subject == "" {
		subject = claims.Username
	}

	var human v1beta1.Human
	err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &human)
	if apierrors.IsNotFound(err) {
		human = v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: h.namespace,
				Labels: map[string]string{
					v1beta1.LabelHumanIdentitySource: idp.Name,
				},
			},
			Spec: v1beta1.HumanSpec{
				Username:        claims.Username,
				DisplayName:     claims.DisplayName,
				Email:           claims.Email,
				PermissionLevel: oidcHumanPermissionLevel,
				IdentitySource: &v1beta1.IdentitySourceSpec{
					Issuer:  idp.Spec.Issuer,
					Subject: subject,
				},
				Note: "provisioned by OIDC login via identity provider " + idp.Name,
			},
		}
		if err := h.client.Create(ctx, &human); err != nil {
			return nil, err
		}
		return &human, nil
	}
	if err != nil {
		return nil, err
	}
	// Subject binding: an existing CR carrying an identitySource must
	// belong to the same issuer/subject — two distinct IdP subjects
	// collapsing onto one DNS-1123 name must never share a Human CR
	// (account confusion). A human already claimed by a DIFFERENT
	// provider is rejected too. A human with no identitySource and no
	// provider label is an admin pre-provisioned account: the first OIDC
	// login adopts it (documented flow, pinned by tests).
	if human.Spec.IdentitySource != nil &&
		(human.Spec.IdentitySource.Issuer != idp.Spec.Issuer || human.Spec.IdentitySource.Subject != subject) {
		return nil, fmt.Errorf("human %q is bound to a different identity source; refusing to link OIDC subject %q (admin must resolve the name collision)", name, subject)
	}
	if human.Spec.IdentitySource == nil && human.Labels[v1beta1.LabelHumanIdentitySource] != "" &&
		human.Labels[v1beta1.LabelHumanIdentitySource] != idp.Name {
		return nil, fmt.Errorf("human %q is managed by identity source %q; refusing to adopt it from provider %q",
			name, human.Labels[v1beta1.LabelHumanIdentitySource], idp.Name)
	}

	changed := false
	if human.Labels == nil {
		human.Labels = map[string]string{}
	}
	if human.Labels[v1beta1.LabelHumanIdentitySource] != idp.Name {
		human.Labels[v1beta1.LabelHumanIdentitySource] = idp.Name
		changed = true
	}
	// Do not clobber admin-maintained fields: fill only what is empty.
	if human.Spec.Email == "" && claims.Email != "" {
		human.Spec.Email = claims.Email
		changed = true
	}
	if human.Spec.DisplayName == "" && claims.DisplayName != "" {
		human.Spec.DisplayName = claims.DisplayName
		changed = true
	}
	if human.Spec.IdentitySource == nil {
		human.Spec.IdentitySource = &v1beta1.IdentitySourceSpec{Issuer: idp.Spec.Issuer, Subject: subject}
		changed = true
	}
	if !changed {
		return &human, nil
	}
	if err := h.client.Update(ctx, &human); err != nil {
		return nil, err
	}
	return &human, nil
}

// auditLogin records the login outcome; audit failures never break the
// login flow (audit.Client degrades gracefully).
func (h *IdentityProviderHandler) auditLogin(ctx context.Context, idpName, who, action, detail string) {
	if h.auditClient == nil {
		return
	}
	h.auditClient.Record(ctx, audit.Event{
		Who:    who,
		Role:   "human",
		Target: idpName,
		Action: action,
		Detail: detail,
	})
}

// validStateCookie checks the state cookie: present, scoped to this IdP,
// and matching the returned state.
func validStateCookie(cookie *http.Cookie, name, state string) bool {
	if cookie == nil || state == "" {
		return false
	}
	parts := strings.SplitN(cookie.Value, "|", 2)
	return len(parts) == 2 && parts[0] == name && parts[1] == state
}

// safeNext validates the ?next= redirect target: only same-host absolute
// paths (starting with "/" but not "//") are honored; anything else
// falls back to "/".
func safeNext(r *http.Request) string {
	next := r.URL.Query().Get("next")
	if next == "" {
		return "/"
	}
	if strings.HasPrefix(next, "//") {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.IsAbs() || u.Host != "" {
		return "/"
	}
	if !strings.HasPrefix(u.Path, "/") {
		return "/"
	}
	return next
}

// oidcHumanName converts an OIDC username into a valid Human CR name
// (DNS-1123). Mirrors controller.DirectoryHumanName; duplicated here to
// keep the server package free of controller internals.
func oidcHumanName(username string) string {
	s := strings.ToLower(strings.TrimSpace(username))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == '.' || r == '@' || r == ' ' || r == '/':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		// Deterministic fallback (sha256 of the username) so the same
		// non-ASCII login always maps to the same Human CR.
		sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
		name = "user-" + hex.EncodeToString(sum[:8])
	}
	const maxNameLen = 253
	if len(name) > maxNameLen {
		name = strings.TrimRight(name[:maxNameLen], "-")
	}
	return name
}
