package slack_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	core "launchpad/internal/core/integrations"
	"launchpad/internal/integrations/slack"
)

type workspaceRepo struct {
	core.SlackWorkspaceRepository
	assignments     map[uuid.UUID]uuid.UUID
	legacyTeam      string
	credentialError error
}

func (r *workspaceRepo) GroupSlackWorkspace(_ context.Context, group uuid.UUID) (uuid.UUID, bool, error) {
	id, ok := r.assignments[group]
	return id, ok, nil
}

func (r *workspaceRepo) GroupLegacySlackTeam(context.Context, uuid.UUID) (string, error) {
	return r.legacyTeam, nil
}

func (r *workspaceRepo) GroupHasWorkspaceOwner(context.Context, uuid.UUID) (bool, error) {
	return true, nil
}

func (r *workspaceRepo) ListSlackWorkspaces(context.Context) ([]core.SlackWorkspaceConnection, error) {
	return nil, nil
}

func (r *workspaceRepo) SlackWorkspaceCredential(_ context.Context, id uuid.UUID) (core.SlackWorkspaceCredential, error) {
	return core.SlackWorkspaceCredential{TokenEncrypted: id.String()}, r.credentialError
}

type workspaceCipher struct {
	core.TokenCipher
	selected string
}

func (c *workspaceCipher) Decrypt(encrypted string) (string, error) {
	c.selected = encrypted
	return "fixture-token", nil
}

type legacyGateway struct {
	core.SlackGateway
	team  string
	calls int
}

func (g *legacyGateway) AuthTest(context.Context) (core.SlackWorkspace, error) {
	g.calls++
	return core.SlackWorkspace{TeamID: g.team}, nil
}

func TestWorkspaceResolversKeepGroupAssignments(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	firstWorkspace, secondWorkspace := uuid.New(), uuid.New()
	repo := &workspaceRepo{assignments: map[uuid.UUID]uuid.UUID{first: firstWorkspace, second: secondWorkspace}}
	cipher := &workspaceCipher{}
	fallback := &legacyGateway{team: "legacy"}
	resolver := slack.NewWorkspaceResolver(repo, cipher, fallback)
	ctx := context.Background()
	for _, group := range []uuid.UUID{first, second, first} {
		if _, err := (slack.AnnouncementResolver{Workspaces: resolver}).ForGroup(ctx, group); err != nil {
			t.Fatal(err)
		}
		if cipher.selected != repo.assignments[group].String() {
			t.Fatal("announcement selected another group's credentials")
		}
		if _, err := resolver.AuditChecker(ctx, group); err != nil {
			t.Fatal(err)
		}
		if cipher.selected != repo.assignments[group].String() {
			t.Fatal("audit selected another group's credentials")
		}
	}
	if fallback.calls != 0 {
		t.Fatal("OAuth groups contacted the legacy workspace")
	}
	repo.credentialError = errors.New("revoked installation")
	if _, err := resolver.ForGroup(ctx, first); err == nil {
		t.Fatal("failed installation must return an error")
	}
	if fallback.calls != 0 {
		t.Fatal("failed installation fell back to the legacy workspace")
	}
}

func TestMigratedGroupUsesVerifiedLegacyWorkspace(t *testing.T) {
	repo := &workspaceRepo{legacyTeam: "legacy"}
	fallback := &legacyGateway{team: "legacy"}
	resolver := slack.NewWorkspaceResolver(repo, nil, fallback)
	ctx := context.Background()
	group := uuid.New()
	gateway, err := resolver.ForGroup(ctx, group)
	if err != nil || gateway != fallback {
		t.Fatalf("migrated legacy group failed to resolve: %v", err)
	}
	fallback.team = "another-workspace"
	if _, err := resolver.ForGroup(ctx, group); err == nil {
		t.Fatal("mismatched server token must be rejected")
	}
	repo.legacyTeam = ""
	if _, err := resolver.ForGroup(ctx, group); err == nil {
		t.Fatal("unassigned owned group must be rejected")
	}
}

func TestTeamResolverRejectsUnrelatedLegacyToken(t *testing.T) {
	fallback := &legacyGateway{team: "legacy"}
	resolver := slack.NewWorkspaceResolver(&workspaceRepo{}, nil, fallback)
	if _, err := resolver.ForTeam(context.Background(), "unrelated"); err == nil {
		t.Fatal("uninstalled workspace resolved to another team's token")
	}
	if gateway, err := resolver.ForTeam(context.Background(), "legacy"); err != nil || gateway != fallback {
		t.Fatalf("legacy event routing failed: %v", err)
	}
}

func TestWorkspaceResolverMissingEncryptionReturnsError(t *testing.T) {
	group := uuid.New()
	repo := &workspaceRepo{assignments: map[uuid.UUID]uuid.UUID{group: uuid.New()}}
	resolver := slack.NewWorkspaceResolver(repo, nil, nil)
	if _, err := resolver.AuditChecker(context.Background(), group); err == nil {
		t.Fatal("audit with missing encryption configuration must fail safely")
	}
	if _, err := (slack.AnnouncementResolver{Workspaces: resolver}).ForGroup(context.Background(), group); err == nil {
		t.Fatal("announcement with missing encryption configuration must fail safely")
	}
}
