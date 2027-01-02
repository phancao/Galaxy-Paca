package e2e_test

import (
	"database/sql"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/platform/authz"
	pgRepo "github.com/Paca-AI/api/internal/repository/postgres"
	"github.com/Paca-AI/api/internal/service/nexussync"
)

// These tests hold one rule: permissions in a project come from the caller's
// current membership, and only from it.

// membershipFixture is a project with its owner and one more member, whose
// role lets them read and write tasks.
type membershipFixture struct {
	env        *e2eEnv
	owner      ownerClient
	member     ownerClient
	memberID   uuid.UUID // users.id
	rowID      string    // project_members.id
	subject    string    // the account's Vortex identity
	projectID  uuid.UUID
	editorRole string
	viewerRole string
}

func newMembershipFixture(t *testing.T) *membershipFixture {
	t.Helper()
	env := newE2EEnv(t)
	f := &membershipFixture{env: env, owner: seedProjectOwner(t, env, "membership-owner")}
	f.projectID = uuid.MustParse(createProjectViaAPI(t, env, f.owner.client, f.owner.token, "membership-"+uuid.NewString(), ""))
	f.editorRole = f.createRole(t, "EDITOR", map[string]any{"tasks.read": true, "tasks.write": true})
	f.viewerRole = f.createRole(t, "VIEWER", map[string]any{"tasks.read": true})

	const username, password = "membership-member", "memberpass1!"
	seedUser(t, env, username, password, username)
	user, err := env.userRepo.FindByUsername(env.ctx, username)
	if err != nil {
		t.Fatalf("find member account: %v", err)
	}
	f.memberID = user.ID
	// Signed in before the link: a linked account has no password (SPA-19168).
	client, token := projectAdminLogin(t, env, username, password)
	f.member = ownerClient{env: env, client: client, token: token}
	f.subject = uuid.NewString()
	if _, err := env.db.ExecContext(env.ctx, `UPDATE users SET oidc_sub = $1 WHERE id = $2`, f.subject, f.memberID.String()); err != nil {
		t.Fatalf("link identity: %v", err)
	}
	f.addMember(t, f.editorRole)
	member, err := env.projectRepo.FindMember(env.ctx, f.projectID, f.memberID)
	if err != nil {
		t.Fatalf("find membership: %v", err)
	}
	f.rowID = member.ID.String()

	f.wantPermissions(t, "tasks.read", "tasks.write")
	return f
}

func (f *membershipFixture) path(suffix string) string {
	return "/api/v1/projects/" + f.projectID.String() + suffix
}

func (f *membershipFixture) createRole(t *testing.T, name string, permissions map[string]any) string {
	t.Helper()
	status, body := f.owner.call(t, http.MethodPost, f.path("/roles"), map[string]any{"role_name": name, "permissions": permissions})
	if status != http.StatusCreated {
		t.Fatalf("create role %s: %d %s", name, status, body)
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Data.ID == "" {
		t.Fatalf("read role %s: %v %s", name, err, body)
	}
	return created.Data.ID
}

func (f *membershipFixture) addMember(t *testing.T, roleID string) {
	t.Helper()
	addMemberViaAPI(t, f.env, f.owner.client, f.owner.token, f.projectID.String(), f.memberID.String(), roleID)
}

func (f *membershipFixture) removeMember(t *testing.T) {
	t.Helper()
	status, body := f.owner.call(t, http.MethodDelete, f.path("/members/"+f.rowID), nil)
	if status != http.StatusNoContent && status != http.StatusOK {
		t.Fatalf("remove member: %d %s", status, body)
	}
}

// wantPermissions checks, on the very next calls, that the member holds
// exactly the wanted permissions: in the store every guarded route reads, in
// the map other services read, and on a route that reads and one that writes.
func (f *membershipFixture) wantPermissions(t *testing.T, want ...string) {
	t.Helper()
	granted, err := pgRepo.NewAuthzPermissionStore(f.env.db).ListProjectPermissions(f.env.ctx, f.memberID, f.projectID)
	if err != nil {
		t.Fatalf("list project permissions: %v", err)
	}
	got := make([]string, 0, len(granted))
	for _, p := range granted {
		got = append(got, string(p))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("project permissions = %v, want %v", got, want)
	}

	status, body := f.member.call(t, http.MethodGet, f.path("/members/me/permissions"), nil)
	if len(want) == 0 {
		if status != http.StatusNotFound {
			t.Errorf("own permission map: %d %s, want 404", status, body)
		}
	} else {
		var answer struct {
			Data struct {
				Permissions map[string]bool `json:"permissions"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &answer); err != nil {
			t.Fatalf("read own permission map: %v %s", err, body)
		}
		if keys := slices.Sorted(maps.Keys(answer.Data.Permissions)); !slices.Equal(keys, want) {
			t.Errorf("own permission map = %v, want %v", keys, want)
		}
	}

	expect := func(permission authz.Permission, method, suffix string, payload any, granted int) {
		t.Helper()
		wantStatus := http.StatusForbidden
		if slices.Contains(want, string(permission)) {
			wantStatus = granted
		}
		if status, body := f.member.call(t, method, f.path(suffix), payload); status != wantStatus {
			t.Errorf("%s %s: %d %s, want %d", method, suffix, status, body, wantStatus)
		}
	}
	expect(authz.PermissionTasksRead, http.MethodGet, "/tasks", nil, http.StatusOK)
	expect(authz.PermissionTasksWrite, http.MethodPost, "/tasks", map[string]any{"title": "by current membership"}, http.StatusCreated)
}

// otherServiceQueries are the statements with which the services that read this
// database themselves turn a membership into the person they act for or write
// to: file, then the name of the SQL constant in it.
var otherServiceQueries = [][2]string{
	{"services/ai-agent/src/agent/galaxy_llm.py", "_SQL_ACTOR"},
	{"deploy/galaxy/notify-bridge/main.py", "SQL_MEMBER"},
}

// pythonSQL reads a triple-quoted SQL constant out of a Python source file.
func pythonSQL(t *testing.T, file, name string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "..", filepath.FromSlash(file))) //nolint:gosec // fixed list above
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	_, rest, found := strings.Cut(string(src), "\n"+name+` = """`)
	query, _, closed := strings.Cut(rest, `"""`)
	if !found || !closed {
		t.Fatalf("%s: no SQL constant %s", file, name)
	}
	return strings.ReplaceAll(query, "%s", "$1")
}

// wantListed checks whether the project and the account still name each other:
// the member list others read, the account's project list, its notifications,
// and the person other services resolve the membership to.
func (f *membershipFixture) wantListed(t *testing.T, want bool) {
	t.Helper()
	ctx := f.env.ctx
	members, err := f.env.projectRepo.ListMembers(ctx, f.projectID)
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	listed := false
	for _, m := range members {
		listed = listed || m.UserID == f.memberID
	}
	if listed != want {
		t.Errorf("account in the member list = %t, want %t", listed, want)
	}
	if _, total, err := f.env.projectRepo.ListAccessible(ctx, f.memberID, 0, 10); err != nil || (total == 1) != want {
		t.Errorf("accessible projects = %d (%v), want listed %t", total, err, want)
	}
	notifications := pgRepo.NewNotificationRepository(f.env.db)
	rows, err := notifications.ListForUser(ctx, f.memberID, 10)
	if err != nil || (len(rows) == 1) != want {
		t.Errorf("notifications = %d (%v), want listed %t", len(rows), err, want)
	}
	if unread, err := notifications.UnreadCount(ctx, f.memberID); err != nil || (unread == 1) != want {
		t.Errorf("unread notifications = %d (%v), want listed %t", unread, err, want)
	}
	for _, q := range otherServiceQueries {
		var subjects []sql.NullString
		query := `SELECT q.oidc_sub FROM (` + pythonSQL(t, q[0], q[1]) + `) q`
		if err := f.env.db.SelectContext(ctx, &subjects, query, f.rowID); err != nil {
			t.Fatalf("%s %s: %v", q[0], q[1], err)
		}
		if named := len(subjects) == 1 && subjects[0].Valid; named != want {
			t.Errorf("%s %s names the account = %t, want %t", q[0], q[1], named, want)
		}
	}
}

func (f *membershipFixture) notifyMember(t *testing.T) {
	t.Helper()
	if _, err := f.env.db.ExecContext(f.env.ctx,
		`INSERT INTO notifications (recipient_user_id, type, project_id) VALUES ($1, 'mentioned', $2)`,
		f.memberID.String(), f.projectID.String()); err != nil {
		t.Fatalf("seed notification: %v", err)
	}
}

func TestE2ECurrentMembership_RemovedFromProject(t *testing.T) {
	f := newMembershipFixture(t)
	f.notifyMember(t)
	f.wantListed(t, true)

	f.removeMember(t)

	f.wantPermissions(t)
	f.wantListed(t, false)
}

func TestE2ECurrentMembership_DeletedAccount(t *testing.T) {
	f := newMembershipFixture(t)
	f.notifyMember(t)

	if err := f.env.userService.Delete(f.env.ctx, f.memberID); err != nil {
		t.Fatalf("delete account: %v", err)
	}

	f.wantPermissions(t)
	f.wantListed(t, false)
}

func TestE2ECurrentMembership_DisabledAccount(t *testing.T) {
	f := newMembershipFixture(t)
	f.notifyMember(t)

	sync := nexussync.New(f.env.userRepo, slog.New(slog.DiscardHandler))
	outcome, err := sync.ApplyUserChanged(f.env.ctx, nexussync.UserChanged{UserID: f.subject, Status: "disabled"})
	if err != nil || outcome != nexussync.OutcomeDeprovisioned {
		t.Fatalf("disable account: %q %v", outcome, err)
	}
	f.wantPermissions(t)
	f.wantListed(t, false)

	// The membership itself was never removed: an account that is active again
	// has the role it had.
	if err := f.env.userRepo.Reactivate(f.env.ctx, f.memberID); err != nil {
		t.Fatalf("restore account: %v", err)
	}
	f.wantPermissions(t, "tasks.read", "tasks.write")
	f.wantListed(t, true)
}

func TestE2ECurrentMembership_AddedAgainWithLowerRole(t *testing.T) {
	f := newMembershipFixture(t)

	f.removeMember(t)
	f.addMember(t, f.viewerRole)
	f.wantPermissions(t, "tasks.read")

	// A removed membership kept as its own row counts for nothing either.
	if _, err := f.env.db.ExecContext(f.env.ctx, `
		INSERT INTO project_members (project_id, user_id, project_role_id, deleted_at) VALUES ($1, $2, $3, now())`,
		f.projectID.String(), f.memberID.String(), f.editorRole); err != nil {
		t.Fatalf("seed removed membership: %v", err)
	}
	f.wantPermissions(t, "tasks.read")
}
