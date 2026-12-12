package transport_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"launchpad/internal/store"
)

func TestLegacySlackGroupResolutionWithMultipleWorkspaces(t *testing.T) {
	pool := newTestPool(t)
	truncate(t, pool, "users", "groups", "integrations")
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	owner, otherOwner := uuid.New(), uuid.New()
	for index, id := range []uuid.UUID{owner, otherOwner} {
		exec(`INSERT INTO users(id,full_name,email,role) VALUES($1,'Coordinator',$2,'coordinator')`, id, []string{"first@fixture.test", "second@fixture.test"}[index])
	}
	group, otherGroup := uuid.New(), uuid.New()
	for index, id := range []uuid.UUID{group, otherGroup} {
		exec(`INSERT INTO groups(id,name,course_name,start_date,workspace_owner_id) VALUES($1,$2,'Course',now(),$3)`, id, id.String(), []uuid.UUID{owner, otherOwner}[index])
		exec(`INSERT INTO group_resources(group_id,provider,resource_type,resource_name,external_resource_id) VALUES($1,'slack','channel','general',$2)`, id, id.String())
	}
	legacy, oauth := uuid.New(), uuid.New()
	exec(`INSERT INTO integrations(id,provider,account_identifier,workspace_owner_id) VALUES($1,'slack','TLEGACY',$2)`, legacy, owner)
	exec(`INSERT INTO integrations(id,provider,account_identifier,workspace_owner_id) VALUES($1,'slack','TOAUTH',$2)`, oauth, owner)
	exec(`INSERT INTO integration_credentials(integration_id,refresh_token_enc,key_id,scopes) VALUES($1,'fixture','fixture',ARRAY['chat:write'])`, oauth)
	repo := store.New(pool)
	assertTeam := func(id uuid.UUID, expected string) {
		t.Helper()
		team, err := repo.GroupLegacySlackTeam(ctx, id)
		if err != nil || team != expected {
			t.Fatalf("legacy team = %q, expected %q, error %v", team, expected, err)
		}
	}
	assertTeam(group, "TLEGACY")
	assertTeam(otherGroup, "")
	exec(`UPDATE groups SET slack_integration_id=$2 WHERE id=$1`, group, oauth)
	assertTeam(group, "")
	id, assigned, err := repo.GroupSlackWorkspace(ctx, group)
	if err != nil || !assigned || id != oauth {
		t.Fatalf("assigned workspace = %v, assigned %v, error %v", id, assigned, err)
	}
	exec(`UPDATE groups SET slack_integration_id=$2 WHERE id=$1`, group, legacy)
	assertTeam(group, "TLEGACY")
	// Revocation must keep an OAuth installation from becoming a legacy install.
	exec(`UPDATE integration_credentials SET revoked_at=now() WHERE integration_id=$1`, oauth)
	exec(`UPDATE groups SET slack_integration_id=$2 WHERE id=$1`, group, oauth)
	assertTeam(group, "")
}
