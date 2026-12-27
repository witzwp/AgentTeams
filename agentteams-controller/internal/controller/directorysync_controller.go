// Directory sync reconciler: reconciles v1beta1.IdentityProvider CRs with
// spec.directorySync.enabled against an external user directory, keeping
// Human CRs and Team memberships in sync (AgentCore "企业账号登录与通讯录
// 同步" parity, docs/design/agentcore-enterprise-features.md §4).
//
// Source strategy: generic OIDC has no standard directory API, so the
// directory is pulled through the injectable DirectorySource interface:
//
//   - StaticDirectorySource serves users from a ConfigMap named
//     "<idp-name>-directory" (key users.json), which on-prem/enterprise
//     directory servers or an external sync job keep up to date. This is
//     the default source.
//   - OIDCClaimsSource is a stub that reports "not supported" unless the
//     provider's discovery document exposes a (proprietary) directory
//     endpoint. It exists so future IdP-specific sources plug in behind
//     the same interface.
//
// Synchronization is requeue-based (RequeueAfter = intervalSeconds); no
// goroutines are spawned.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
)

const (
	// defaultDirectorySyncInterval is the fallback sync period when
	// spec.directorySync.intervalSeconds is unset (5 minutes).
	defaultDirectorySyncInterval = 300 * time.Second

	// AnnotationDirectoryDisabled marks a Human that was deprovisioned by
	// directory sync (DeactivateMissing). The Human CR itself is NOT
	// deleted — the annotation drives workspace access removal decisions
	// and protects against re-creation loops.
	AnnotationDirectoryDisabled = "agentteams.io/directory-disabled"

	// directoryDisabledNote is appended to Human.Spec.Note when the
	// directory sync deactivates a user.
	directoryDisabledNote = "deactivated by directory sync"

	// Human permission level assigned to directory-provisioned users:
	// 2 = team scope (the IdP group mapping grants team access).
	directoryUserPermissionLevel = 2
)

// DirectoryUser is one user entry of an external directory.
type DirectoryUser struct {
	// Username is the directory login name; it becomes the Human CR name
	// (sanitized to a DNS-1123 label).
	Username string `json:"username"`
	// Email is the user's mail address, synced to Human.Spec.Email.
	Email string `json:"email,omitempty"`
	// DisplayName is the human-readable name, synced to
	// Human.Spec.DisplayName.
	DisplayName string `json:"displayName,omitempty"`
	// Groups are the directory groups; matched against
	// spec.directorySync.teamMapping for Team membership.
	Groups []string `json:"groups,omitempty"`
	// Active false deactivates the Human (DeactivateMissing semantics).
	Active bool `json:"active"`
}

// DirectorySource abstracts where directory users come from.
type DirectorySource interface {
	// ListUsers returns the current directory snapshot.
	ListUsers(ctx context.Context) ([]DirectoryUser, error)
}

// StaticDirectorySource serves a fixed user list parsed from a ConfigMap
// users.json payload. Intended for on-prem/enterprise directory servers
// (LDAP/AD sync jobs) that push the user roster into the cluster.
type StaticDirectorySource struct {
	users []DirectoryUser
}

// NewStaticDirectorySource parses a users.json ConfigMap payload
// ([]DirectoryUser) into a source.
func NewStaticDirectorySource(data []byte) (*StaticDirectorySource, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return &StaticDirectorySource{}, nil
	}
	var users []DirectoryUser
	if err := json.Unmarshal(data, &users); err != nil {
		return nil, fmt.Errorf("parse users.json: %w", err)
	}
	for i := range users {
		if users[i].Username == "" {
			return nil, fmt.Errorf("users.json entry %d has empty username", i)
		}
	}
	return &StaticDirectorySource{users: users}, nil
}

// ListUsers returns the static snapshot.
func (s *StaticDirectorySource) ListUsers(_ context.Context) ([]DirectoryUser, error) {
	return append([]DirectoryUser(nil), s.users...), nil
}

// OIDCClaimsSource is a placeholder directory source backed by the OIDC
// provider. Generic OIDC has no directory API, so ListUsers reports "not
// supported" unless the provider's discovery document exposes a
// proprietary directory endpoint; a future implementation can then call
// that endpoint through the provider's injectable HTTP client.
type OIDCClaimsSource struct {
	// DirectoryEndpointURL is the discovery-advertised directory endpoint;
	// empty means the provider has none.
	DirectoryEndpointURL string
}

// NewOIDCClaimsSource builds the source for a provider. When the provider
// exposes no directory endpoint the returned source always errors.
func NewOIDCClaimsSource(directoryEndpointURL string) *OIDCClaimsSource {
	return &OIDCClaimsSource{DirectoryEndpointURL: directoryEndpointURL}
}

// ListUsers lists users from the provider directory endpoint. Generic
// OIDC providers do not advertise one, in which case this fails loudly so
// the reconciler surfaces the missing integration instead of silently
// syncing an empty directory.
func (s *OIDCClaimsSource) ListUsers(_ context.Context) ([]DirectoryUser, error) {
	if s.DirectoryEndpointURL == "" {
		return nil, errors.New("oidc directory source: provider does not expose a directory endpoint (not supported)")
	}
	return nil, errors.New("oidc directory source: directory endpoint calls are not implemented yet")
}

// DirectorySyncReconciler syncs an IdentityProvider's external directory
// into Human CRs and Team memberships.
type DirectorySyncReconciler struct {
	client.Client
	APIReader      client.Reader
	Namespace      string
	ControllerName string
	Audit          *audit.Client

	// SourceFor overrides directory source resolution (tests). When nil,
	// the ConfigMap "<idp-name>-directory" in r.Namespace is used.
	SourceFor func(idp *v1beta1.IdentityProvider) (DirectorySource, error)

	// Now is injectable for tests.
	Now func() time.Time
}

// SetupWithManager registers the reconciler for IdentityProvider CRs.
func (r *DirectorySyncReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.IdentityProvider{}).
		Build(r)
}

// Reconcile performs one directory sync pass and requeues after
// intervalSeconds when sync is enabled.
func (r *DirectorySyncReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := logr.FromContextOrDiscard(ctx).WithValues("identityprovider", req.Name)

	var idp v1beta1.IdentityProvider
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: req.Name}, &idp); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	interval := syncInterval(&idp)
	if idp.Spec.DirectorySync == nil || idp.Spec.DirectorySync.Enabled == nil || !*idp.Spec.DirectorySync.Enabled {
		log.V(1).Info("directory sync disabled")
		r.setCondition(&idp, metav1.ConditionFalse, "Disabled", "directory sync is disabled")
		idp.Status.Phase = v1beta1.IdentityProviderPhaseReady
		idp.Status.ObservedGeneration = idp.Generation
		if err := r.Status().Update(ctx, &idp); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, nil
	}

	source, err := r.sourceFor(&idp)
	if err != nil {
		log.Error(err, "resolve directory source")
		return r.fail(ctx, &idp, interval, err)
	}
	users, err := source.ListUsers(ctx)
	if err != nil {
		log.Error(err, "list directory users")
		return r.fail(ctx, &idp, interval, err)
	}

	if err := r.syncUsers(ctx, log, &idp, users); err != nil {
		log.Error(err, "sync directory users")
		return r.fail(ctx, &idp, interval, err)
	}

	now := metav1.NewTime(r.now())
	idp.Status.Phase = v1beta1.IdentityProviderPhaseReady
	idp.Status.LastSync = &now
	idp.Status.LastError = ""
	idp.Status.SyncedUsers = int32(countActive(users))
	idp.Status.ObservedGeneration = idp.Generation
	r.setCondition(&idp, metav1.ConditionTrue, "Synced", "directory sync completed")
	if err := r.Status().Update(ctx, &idp); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: interval}, nil
}

// sourceFor resolves the directory source, defaulting to the ConfigMap
// "<idp-name>-directory" (key users.json).
func (r *DirectorySyncReconciler) sourceFor(idp *v1beta1.IdentityProvider) (DirectorySource, error) {
	if r.SourceFor != nil {
		return r.SourceFor(idp)
	}
	var cm corev1.ConfigMap
	err := r.Get(context.Background(), types.NamespacedName{Namespace: r.Namespace, Name: idp.Name + "-directory"}, &cm)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("directory ConfigMap %s/%s not found (create it with a users.json key or disable directorySync)", r.Namespace, idp.Name+"-directory")
	}
	if err != nil {
		return nil, err
	}
	data, ok := cm.Data["users.json"]
	if !ok {
		if bin, ok := cm.BinaryData["users.json"]; ok {
			data = string(bin)
			ok = true
		}
		if !ok {
			return nil, fmt.Errorf("directory ConfigMap %s/%s has no users.json key", r.Namespace, idp.Name+"-directory")
		}
	}
	return NewStaticDirectorySource([]byte(data))
}

// syncUsers reconciles one directory snapshot: create/update Humans for
// active users, deactivate Humans that disappeared (DeactivateMissing),
// and sync Team memberships via teamMapping.
func (r *DirectorySyncReconciler) syncUsers(ctx context.Context, log logr.Logger, idp *v1beta1.IdentityProvider, users []DirectoryUser) error {
	mapping := map[string]string{}
	if idp.Spec.DirectorySync != nil {
		mapping = idp.Spec.DirectorySync.TeamMapping
	}
	deactivateMissing := idp.Spec.DirectorySync != nil && idp.Spec.DirectorySync.DeactivateMissing != nil && *idp.Spec.DirectorySync.DeactivateMissing

	desired := map[string]DirectoryUser{}
	for _, u := range users {
		if !u.Active {
			continue
		}
		name := DirectoryHumanName(u.Username)
		if _, dup := desired[name]; dup {
			log.Info("skipping duplicate directory username", "username", u.Username)
			continue
		}
		desired[name] = u
	}

	var existing v1beta1.HumanList
	if err := r.List(ctx, &existing, client.InNamespace(r.Namespace),
		client.MatchingLabels{v1beta1.LabelHumanIdentitySource: idp.Name}); err != nil {
		return err
	}
	existingByName := map[string]*v1beta1.Human{}
	for i := range existing.Items {
		existingByName[existing.Items[i].Name] = &existing.Items[i]
	}

	// Create or update Humans for every active directory user.
	for name, u := range desired {
		human, found := existingByName[name]
		if !found {
			if err := r.createHuman(ctx, idp, name, u); err != nil {
				return err
			}
			continue
		}
		if err := r.updateHuman(ctx, human, u); err != nil {
			return err
		}
	}

	// Deactivate synced Humans missing from the directory.
	if deactivateMissing {
		for name, human := range existingByName {
			if _, ok := desired[name]; ok {
				continue
			}
			if err := r.deactivateHuman(ctx, idp, mapping, name, human); err != nil {
				return err
			}
		}
	}

	// Team membership sync, restricted to teams named in teamMapping.
	return r.syncTeamMemberships(ctx, log, idp, mapping, desired, existingByName, deactivateMissing)
}

// createHuman provisions a new Human CR for a directory user.
func (r *DirectorySyncReconciler) createHuman(ctx context.Context, idp *v1beta1.IdentityProvider, name string, u DirectoryUser) error {
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: r.Namespace,
			Labels: map[string]string{
				v1beta1.LabelHumanIdentitySource: idp.Name,
			},
		},
		Spec: v1beta1.HumanSpec{
			DisplayName:     u.DisplayName,
			Username:        u.Username,
			Email:           u.Email,
			PermissionLevel: directoryUserPermissionLevel,
			IdentitySource: &v1beta1.IdentitySourceSpec{
				Issuer:  idp.Spec.Issuer,
				Subject: directorySubject(u),
			},
			Note: "provisioned by directory sync from identity provider " + idp.Name,
		},
	}
	if r.ControllerName != "" {
		human.Labels[v1beta1.LabelController] = r.ControllerName
	}
	if err := r.Create(ctx, human); err != nil {
		return fmt.Errorf("create human %s: %w", name, err)
	}
	r.recordAudit(ctx, idp, "directory.user_provision", u.Username)
	return nil
}

// updateHuman refreshes mutable directory-owned fields when they changed.
func (r *DirectorySyncReconciler) updateHuman(ctx context.Context, human *v1beta1.Human, u DirectoryUser) error {
	changed := false
	if human.Spec.Email != u.Email {
		human.Spec.Email = u.Email
		changed = true
	}
	if human.Spec.DisplayName != u.DisplayName {
		human.Spec.DisplayName = u.DisplayName
		changed = true
	}
	if human.Spec.Username != u.Username {
		human.Spec.Username = u.Username
		changed = true
	}
	if human.Annotations[AnnotationDirectoryDisabled] == "true" {
		if human.Annotations == nil {
			human.Annotations = map[string]string{}
		}
		delete(human.Annotations, AnnotationDirectoryDisabled)
		changed = true
	}
	if !changed {
		return nil
	}
	if err := r.Update(ctx, human); err != nil {
		return fmt.Errorf("update human %s: %w", human.Name, err)
	}
	return nil
}

// deactivateHuman disables workspace access for a user absent from the
// directory: it annotates the Human (the CR is intentionally not deleted)
// and removes the user's membership from every team named in teamMapping.
func (r *DirectorySyncReconciler) deactivateHuman(ctx context.Context, idp *v1beta1.IdentityProvider, mapping map[string]string, name string, human *v1beta1.Human) error {
	username := human.Spec.Username
	if username == "" {
		username = name
	}
	if human.Annotations == nil {
		human.Annotations = map[string]string{}
	}
	if human.Annotations[AnnotationDirectoryDisabled] != "true" || !strings.Contains(human.Spec.Note, directoryDisabledNote) {
		human.Annotations[AnnotationDirectoryDisabled] = "true"
		if !strings.Contains(human.Spec.Note, directoryDisabledNote) {
			human.Spec.Note = strings.TrimSpace(human.Spec.Note + " " + directoryDisabledNote)
		}
		if err := r.Update(ctx, human); err != nil {
			return fmt.Errorf("annotate deactivated human %s: %w", name, err)
		}
		r.recordAudit(ctx, idp, "directory.user_deactivate", username)
	}

	for _, teamName := range uniqueValues(mapping) {
		if err := r.removeTeamMembership(ctx, teamName, name); err != nil {
			return err
		}
	}
	return nil
}

// syncTeamMemberships ensures every active user is a member of each Team
// their directory groups map to, and that users no longer mapped (or
// deactivated) are removed from those same teams. Teams not referenced by
// teamMapping are never touched.
func (r *DirectorySyncReconciler) syncTeamMemberships(ctx context.Context, log logr.Logger, idp *v1beta1.IdentityProvider, mapping map[string]string, desired map[string]DirectoryUser, existingByName map[string]*v1beta1.Human, deactivateMissing bool) error {
	teams := uniqueValues(mapping)

	// Remove memberships for synced humans that are not active anymore.
	if deactivateMissing {
		for name := range existingByName {
			if _, ok := desired[name]; ok {
				continue
			}
			for _, teamName := range teams {
				if err := r.removeTeamMembership(ctx, teamName, name); err != nil {
					return err
				}
			}
		}
	}

	// Ensure/revoke memberships for active users: a user must be a member
	// of exactly the teams their CURRENT groups map to. A user dropped from
	// a directory group loses the mapped team membership (stale-access
	// fix); teams not referenced by teamMapping are never touched.
	for name, u := range desired {
		mappedTeams := map[string]bool{}
		for _, group := range u.Groups {
			if teamName, ok := mapping[group]; ok && teamName != "" {
				mappedTeams[teamName] = true
			}
		}
		for _, teamName := range teams {
			if mappedTeams[teamName] {
				if err := r.ensureTeamMembership(ctx, log, teamName, name); err != nil {
					return err
				}
			} else {
				if err := r.removeTeamMembership(ctx, teamName, name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ensureTeamMembership appends the human to Team.Spec.HumanMembers when
// missing. Team.Status is left untouched — the TeamReconciler owns it.
func (r *DirectorySyncReconciler) ensureTeamMembership(ctx context.Context, log logr.Logger, teamName, humanName string) error {
	var team v1beta1.Team
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: teamName}, &team); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("teamMapping references a missing Team; skipping membership", "team", teamName, "human", humanName)
			return nil
		}
		return err
	}
	for _, m := range team.Spec.HumanMembers {
		if m.Name == humanName {
			return nil
		}
	}
	team.Spec.HumanMembers = append(team.Spec.HumanMembers, v1beta1.TeamMemberSpec{
		Name: humanName,
		Role: "member",
	})
	if err := r.Update(ctx, &team); err != nil {
		return fmt.Errorf("add %s to team %s: %w", humanName, teamName, err)
	}
	return nil
}

// removeTeamMembership drops the human from Team.Spec.HumanMembers.
func (r *DirectorySyncReconciler) removeTeamMembership(ctx context.Context, teamName, humanName string) error {
	var team v1beta1.Team
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: teamName}, &team); err != nil {
		return client.IgnoreNotFound(err)
	}
	kept := team.Spec.HumanMembers[:0]
	found := false
	for _, m := range team.Spec.HumanMembers {
		if m.Name == humanName {
			found = true
			continue
		}
		kept = append(kept, m)
	}
	if !found {
		return nil
	}
	team.Spec.HumanMembers = kept
	if err := r.Update(ctx, &team); err != nil {
		return fmt.Errorf("remove %s from team %s: %w", humanName, teamName, err)
	}
	return nil
}

// fail records a Failed sync status and requeues after the interval.
func (r *DirectorySyncReconciler) fail(ctx context.Context, idp *v1beta1.IdentityProvider, interval time.Duration, syncErr error) (reconcile.Result, error) {
	idp.Status.Phase = v1beta1.IdentityProviderPhaseFailed
	idp.Status.LastError = syncErr.Error()
	idp.Status.ObservedGeneration = idp.Generation
	r.setCondition(idp, metav1.ConditionFalse, "SyncFailed", syncErr.Error())
	if err := r.Status().Update(ctx, idp); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: interval}, nil
}

// setCondition updates the Ready condition following metav1 semantics.
func (r *DirectorySyncReconciler) setCondition(idp *v1beta1.IdentityProvider, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&idp.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: idp.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	})
}

// recordAudit appends a directory sync audit event. A nil audit client is
// tolerated (unit tests).
func (r *DirectorySyncReconciler) recordAudit(ctx context.Context, idp *v1beta1.IdentityProvider, action, username string) {
	if r.Audit == nil {
		return
	}
	r.Audit.Record(ctx, audit.Event{
		Who:    "directory-sync/" + idp.Name,
		Role:   "system",
		When:   r.now(),
		Target: username,
		Action: action,
		Detail: "identity provider " + idp.Name,
	})
}

func (r *DirectorySyncReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// syncInterval returns the configured interval or the 300s default.
func syncInterval(idp *v1beta1.IdentityProvider) time.Duration {
	if idp.Spec.DirectorySync != nil && idp.Spec.DirectorySync.IntervalSeconds != nil && *idp.Spec.DirectorySync.IntervalSeconds > 0 {
		return time.Duration(*idp.Spec.DirectorySync.IntervalSeconds) * time.Second
	}
	return defaultDirectorySyncInterval
}

func countActive(users []DirectoryUser) int {
	n := 0
	for _, u := range users {
		if u.Active {
			n++
		}
	}
	return n
}

// uniqueValues returns the sorted deduplicated values of m.
func uniqueValues(m map[string]string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(m))
	for _, v := range m {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// directorySubject picks a stable identity subject claim for the Human.
func directorySubject(u DirectoryUser) string {
	if u.Email != "" {
		return u.Email
	}
	return u.Username
}

// DirectoryHumanName converts a directory username into a valid Human CR
// name (DNS-1123 subdomain): lowercased, unsafe runes become '-', and a
// fallback hash guarantees non-empty output for usernames like "@@@".
func DirectoryHumanName(username string) string {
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
		default:
			// drop other runes entirely
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		sum := sha256.Sum256([]byte(s))
		name = "user-" + hex.EncodeToString(sum[:])[:8]
	}
	const maxNameLen = 253
	if len(name) > maxNameLen {
		name = name[:maxNameLen]
		name = strings.TrimRight(name, "-")
	}
	return name
}
