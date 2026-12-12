package transport_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"launchpad/internal/core/auth"
)

func registerCoordinatorForTest(t *testing.T, srv *httptest.Server, email string) string {
	t.Helper()
	body := `{"fullName":"Workspace Owner","email":"` + email + `","password":"strong-password-123"}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/auth/register", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register %s: status %d", email, resp.StatusCode)
	}
	var session struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
		t.Fatal(err)
	}
	if session.Token == "" {
		t.Fatal("registration returned no session token")
	}
	return session.Token
}

func TestRosterEmailCanRegisterIndependentAccount(t *testing.T) {
	srv, service, pool := newAuthApp(t)
	owner := registerCoordinatorForTest(t, srv, "roster-owner@launchpad.test")
	status, group := doBearerJSON(t, srv, owner, http.MethodPost, "/api/groups", `{"name":"Roster identity","courseName":"Course","startDate":"2026-12-01","studentEmails":["member@launchpad.test"],"staffEmails":["staff@launchpad.test"],"lecturerEmails":["lecturer@launchpad.test"]}`)
	if status != http.StatusCreated {
		t.Fatalf("create group: %d %v", status, group)
	}
	ctx := context.Background()
	before, err := service.Repo.UserByEmail(ctx, "member@launchpad.test")
	if err != nil {
		t.Fatal(err)
	}
	token := registerCoordinatorForTest(t, srv, "  MEMBER@launchpad.test ")
	after, err := service.Authenticate(ctx, token)
	if err != nil || after.ID != before.ID || after.Role != auth.RoleCoordinator {
		t.Fatalf("registered identity: %+v error %v", after, err)
	}
	var members int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM group_members WHERE user_id=$1 AND group_id=$2 AND member_role='student'`, before.ID, group["id"]).Scan(&members); err != nil || members != 1 {
		t.Fatalf("roster membership lost: count %d error %v", members, err)
	}
	if code, _ := doBearerJSON(t, srv, token, http.MethodGet, "/api/groups/"+group["id"].(string), ""); code != http.StatusForbidden {
		t.Fatalf("registration exposed another owner's group: %d", code)
	}
	code, listing := doBearerJSON(t, srv, token, http.MethodGet, "/api/groups", "")
	if code != http.StatusOK || listing["page"].(map[string]any)["total"] != float64(0) {
		t.Fatalf("new account has no private workspace: %d %v", code, listing)
	}
}

func TestRegistrationPreservesExistingAccounts(t *testing.T) {
	srv, service, _ := newAuthApp(t)
	ctx := context.Background()
	for _, role := range []string{auth.RoleAdmin, auth.RoleLecturer, auth.RoleTA, auth.RoleCoordinator} {
		email := role + "-reserved@launchpad.test"
		if _, err := service.Repo.CreateUser(ctx, email, "Reserved account", role); err != nil {
			t.Fatal(err)
		}
		code, _ := doBearerJSON(t, srv, "", http.MethodPost, "/api/auth/register", fmt.Sprintf(`{"email":%q,"fullName":"Attempt","password":"strong-password-123"}`, email))
		if code != http.StatusConflict {
			t.Fatalf("registration claimed reserved %s account: %d", role, code)
		}
	}
	if _, err := service.CreateUserWithPassword(ctx, "existing-student@launchpad.test", "Existing", auth.RoleStudent, "existing-password-123"); err != nil {
		t.Fatal(err)
	}
	code, _ := doBearerJSON(t, srv, "", http.MethodPost, "/api/auth/register", `{"email":"existing-student@launchpad.test","fullName":"Attempt","password":"replacement-password-123"}`)
	if code != http.StatusConflict {
		t.Fatalf("registration overwrote an existing credential: %d", code)
	}
	if _, err := service.Login(ctx, "existing-student@launchpad.test", "existing-password-123"); err != nil {
		t.Fatalf("existing password stopped working: %v", err)
	}
}

func TestConcurrentRosterRegistrationCreatesOneCredential(t *testing.T) {
	srv, service, pool := newAuthApp(t)
	ctx := context.Background()
	user, err := service.Repo.CreateUser(ctx, "concurrent-roster@launchpad.test", "Roster", auth.RoleStudent)
	if err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	results := make([]int, 2)
	for index := range results {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			body := fmt.Sprintf(`{"email":"concurrent-roster@launchpad.test","fullName":"Member","password":"concurrent-password-%d"}`, index)
			response, err := srv.Client().Post(srv.URL+"/api/auth/register", "application/json", strings.NewReader(body))
			if err != nil {
				t.Error(err)
				return
			}
			defer response.Body.Close()
			results[index] = response.StatusCode
		}(index)
	}
	wait.Wait()
	winner := -1
	for index, status := range results {
		if status == http.StatusCreated {
			if winner != -1 {
				t.Fatal("both registrations succeeded")
			}
			winner = index
		} else if status != http.StatusConflict {
			t.Fatalf("unexpected registration status %d", status)
		}
	}
	if winner == -1 {
		t.Fatal("neither registration succeeded")
	}
	if _, err := service.Login(ctx, user.Email, fmt.Sprintf("concurrent-password-%d", winner)); err != nil {
		t.Fatalf("winning credential failed: %v", err)
	}
	var credentials int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_credentials WHERE user_id=$1`, user.ID).Scan(&credentials); err != nil || credentials != 1 {
		t.Fatalf("credentials count %d, error %v", credentials, err)
	}
}

func TestAdministratorUsernameLogin(t *testing.T) {
	srv, service, _ := newAuthApp(t)
	if _, err := service.CreateUserWithPassword(context.Background(), auth.AdministratorEmail, "Administrator", auth.RoleAdmin, "administrator-password-123"); err != nil {
		t.Fatal(err)
	}
	code, response := doBearerJSON(t, srv, "", http.MethodPost, "/api/auth/login", `{"email":"  Administrator  ","password":"administrator-password-123"}`)
	if code != http.StatusOK {
		t.Fatalf("administrator username login: %d %v", code, response)
	}
	if response["user"].(map[string]any)["role"] != "admin" || response["user"].(map[string]any)["username"] != "administrator" {
		t.Fatalf("administrator login has the wrong role: %v", response)
	}
	code, _ = doBearerJSON(t, srv, response["token"].(string), http.MethodGet, "/api/admin/users", "")
	if code != http.StatusOK {
		t.Fatalf("administrator cannot manage accounts: %d", code)
	}
	code, _ = doBearerJSON(t, srv, "", http.MethodPost, "/api/auth/register", fmt.Sprintf(`{"email":%q,"fullName":"Attempt","password":"registration-password-123"}`, auth.AdministratorEmail))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("public signup accepted the administrator address: %d", code)
	}
	code, _ = doBearerJSON(t, srv, "", http.MethodPost, "/api/auth/login", `{"email":"administrator","password":"wrong-password-123"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("administrator login accepted the wrong password: %d", code)
	}
}

func TestCoordinatorRegistrationCreatesPrivateWorkspace(t *testing.T) {
	srv, _, _ := newAuthApp(t)
	alpha := registerCoordinatorForTest(t, srv, "workspace-alpha@launchpad.test")
	beta := registerCoordinatorForTest(t, srv, "workspace-beta@launchpad.test")

	create := func(token string) string {
		status, body := doBearerJSON(t, srv, token, http.MethodPost, "/api/groups", `{"name":"Private Cohort","courseName":"Course","startDate":"2026-12-01","studentEmails":[],"staffEmails":["staff@workspace.test"],"lecturerEmails":["lecturer@workspace.test"]}`)
		if status != http.StatusCreated {
			t.Fatalf("create group: status %d, body %v", status, body)
		}
		id, _ := body["id"].(string)
		if id == "" {
			t.Fatal("created group has no ID")
		}
		return id
	}
	alphaGroup := create(alpha)
	betaGroup := create(beta) // same group name is allowed in a separate account

	status, result := doBearerJSON(t, srv, alpha, http.MethodGet, "/api/groups", "")
	if status != http.StatusOK {
		t.Fatalf("list Alpha groups: %d %v", status, result)
	}
	page := result["page"].(map[string]any)
	if page["total"] != float64(1) {
		t.Fatalf("Alpha sees %v groups, want 1", page["total"])
	}
	if code, _ := doBearerJSON(t, srv, alpha, http.MethodGet, "/api/groups/"+betaGroup, ""); code != http.StatusForbidden {
		t.Fatalf("Alpha read Beta's group: %d, want 403", code)
	}
	if code, _ := doBearerJSON(t, srv, beta, http.MethodGet, "/api/groups/"+alphaGroup, ""); code != http.StatusForbidden {
		t.Fatalf("Beta read Alpha's group: %d, want 403", code)
	}
	status, result = doBearerJSON(t, srv, beta, http.MethodGet, "/api/groups", "")
	if status != http.StatusOK || result["page"].(map[string]any)["total"] != float64(1) {
		t.Fatalf("Beta group list is not isolated: %d %v", status, result)
	}
}
