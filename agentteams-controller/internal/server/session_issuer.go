package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/controller/humanidentity/externalsso"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// matrixSessionIssuer implements IdentityProviderHandler's SessionIssuer
// seam with the platform's native credential: it derives the SSO Matrix
// localpart (hex(sha256(issuer+"\x00"+subject))[:16], the same derivation
// the external_sso identity source uses), makes sure the account exists,
// logs in via the AppService, and stores the access token in an HttpOnly
// cookie. No parallel session store, no new token format — one auth path,
// one audit surface.
type matrixSessionIssuer struct {
	provisioner *service.Provisioner
}

// NewMatrixSessionIssuer builds the OIDC session issuer on top of the
// existing AppService login path (NOT the worker credential store: Humans
// have no entry there, and the SSO localpart differs from the raw username).
func NewMatrixSessionIssuer(p *service.Provisioner) *matrixSessionIssuer {
	return &matrixSessionIssuer{provisioner: p}
}

// IssueSession mints a Matrix token for the Human's SSO identity and sets
// the session cookie. The 24h cookie lifetime matches the dashboard's
// day-scale usage; the token itself is independently validated by whoami
// on every request.
func (m *matrixSessionIssuer) IssueSession(w http.ResponseWriter, human *v1beta1.Human) error {
	src := human.Spec.IdentitySource
	if src == nil || src.Issuer == "" || src.Subject == "" {
		return fmt.Errorf("human %q has no identitySource; OIDC sessions require an SSO-provisioned Matrix identity", human.Name)
	}
	localpart, err := externalsso.MatrixLocalpart(src.Issuer, src.Subject)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	token, err := m.provisioner.LoginAppServiceUser(ctx, localpart)
	if err != nil {
		// First login may race the HumanReconciler: create the account
		// with the same deterministic localpart and retry the login.
		creds, regErr := m.provisioner.RegisterAppServiceUser(ctx, localpart)
		if regErr != nil {
			return fmt.Errorf("matrix login for SSO identity %q failed (%v); registration retry also failed: %w", localpart, err, regErr)
		}
		if creds.AccessToken != "" {
			token = creds.AccessToken
		} else if token, err = m.provisioner.LoginAppServiceUser(ctx, localpart); err != nil {
			return err
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     authpkg.SessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   24 * 60 * 60,
	})
	return nil
}
