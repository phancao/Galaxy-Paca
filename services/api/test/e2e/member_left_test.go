package e2e_test

// SPA-19181: tenant.member.left ends what a person was given in that one company
// before they left it, whenever the event arrives, and is confirmed only when
// all of it is done.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	projectdom "github.com/Paca-AI/api/internal/domain/project"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	pgRepo "github.com/Paca-AI/api/internal/repository/postgres"
)

// person is one Vortex person's account in one company.
type person struct {
	app     *multiTenantApp
	tenant  string
	subject string
	id      uuid.UUID
}

func (a *multiTenantApp) person(t *testing.T, tenant, subject string) person {
	t.Helper()
	return person{a, tenant, subject, a.addAccount(t, tenant, subject, subject+"@"+tenant+".test")}
}

// grants is an API key, a session and a project membership given at one moment.
type grants struct {
	of      person
	key     string
	since   time.Time
	project uuid.UUID
}

func (p person) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	res, err := p.app.dbs[p.tenant].ExecContext(t.Context(), query, args...)
	if err != nil {
		t.Fatalf("%s: %s: %v", p.tenant, query, err)
	}
	if n, _ := res.RowsAffected(); n == 0 && strings.HasPrefix(query, "UPDATE") {
		t.Fatalf("%s: %s: no row", p.tenant, query)
	}
}

func (p person) role(t *testing.T, name string) uuid.UUID {
	t.Helper()
	var id string
	if err := p.app.dbs[p.tenant].GetContext(t.Context(), &id,
		`SELECT id FROM project_roles WHERE project_id IS NULL AND role_name = $1`, name); err != nil {
		t.Fatalf("find project role %s: %v", name, err)
	}
	return uuid.MustParse(id)
}

func (p person) join(t *testing.T, project uuid.UUID) {
	t.Helper()
	if err := pgRepo.NewProjectRepository(p.app.dbs[p.tenant]).AddMember(t.Context(), &projectdom.ProjectMember{
		ID: uuid.New(), ProjectID: project, UserID: p.id, ProjectRoleID: p.role(t, "PROJECT_OWNER"),
	}); err != nil {
		t.Fatalf("join project: %v", err)
	}
}

// given gives the person one of each, as if it had happened at the given moment.
func (p person) given(t *testing.T, at time.Time) grants {
	t.Helper()
	g := grants{of: p, since: at, project: uuid.New(), key: p.app.apiKeyFrom(t, p.tenant, p.id, at)}
	p.exec(t, `INSERT INTO projects (id, name) VALUES ($1, $2)`, g.project.String(), "left-"+g.project.String())
	p.join(t, g.project)
	p.exec(t, `UPDATE project_members SET created_at = $1 WHERE project_id = $2`, at, g.project.String())
	return g
}

func (g grants) membershipOpen(t *testing.T) bool {
	t.Helper()
	var open bool
	if err := g.of.app.dbs[g.of.tenant].GetContext(t.Context(), &open,
		`SELECT deleted_at IS NULL FROM project_members WHERE project_id = $1 AND user_id = $2`,
		g.project.String(), g.of.id.String()); err != nil {
		t.Fatalf("read membership: %v", err)
	}
	return open
}

// want checks the three grants the way a client would use them.
func (g grants) want(t *testing.T, step string, alive bool) {
	t.Helper()
	status := http.StatusUnauthorized
	if alive {
		status = http.StatusOK
	}
	if got := g.of.app.useKey(t, g.key); got != status {
		t.Errorf("%s: API key answers %d, want %d", step, got, status)
	}
	// A new token of the same session: each one works only once.
	token, err := jwttoken.New(e2eJWTSecret, e2eAccessTTL, e2eRefreshTTL).ForTenant(g.of.tenant).
		IssueRefreshSince(g.since, g.of.id.String(), "person", userdom.RoleUser, uuid.NewString(), true, e2eRefreshTTL)
	if err != nil {
		t.Fatal(err)
	}
	if got, answer, _ := g.of.app.refresh(t, token); got != status {
		t.Errorf("%s: session answers %d %s, want %d", step, got, answer, status)
	}
	if open := g.membershipOpen(t); open != alive {
		t.Errorf("%s: project membership open = %v, want %v", step, open, alive)
	}
}

// left delivers tenant.member.left and returns the status and the confirmed id.
func (p person) left(t *testing.T, eventID string, at time.Time) (int, string) {
	t.Helper()
	status, answer := p.app.deliverBody(t, map[string]any{
		"type": "tenant.member.left", "_id": eventID, "user_id": p.subject, "tenant": p.tenant,
		"left_at": at.UTC().Format("2006-01-02T15:04:05.000000-07:00"),
	})
	var body struct {
		Confirmed string `json:"confirmed"`
	}
	if err := json.Unmarshal([]byte(answer), &body); err != nil {
		t.Fatalf("answer %q: %v", answer, err)
	}
	return status, body.Confirmed
}

func (p person) leftDone(t *testing.T, eventID string, at time.Time) {
	t.Helper()
	if status, confirmed := p.left(t, eventID, at); status != http.StatusOK || confirmed != eventID {
		t.Fatalf("event %s: %d, confirmed %q", eventID, status, confirmed)
	}
}

func (p person) globalRole(t *testing.T) string {
	t.Helper()
	var name string
	if err := p.app.dbs[p.tenant].GetContext(t.Context(), &name,
		`SELECT gr.name FROM users u JOIN global_roles gr ON gr.id = u.role_id WHERE u.id = $1`, p.id.String()); err != nil {
		t.Fatal(err)
	}
	return name
}

func (p person) makeAdmin(t *testing.T) {
	t.Helper()
	roles := pgRepo.NewGlobalRoleRepository(p.app.dbs[p.tenant])
	admin, err := roles.FindByName(t.Context(), userdom.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := roles.ReplaceUserRoles(t.Context(), p.id, []uuid.UUID{admin.ID}); err != nil {
		t.Fatal(err)
	}
}

func TestE2EMemberLeft(t *testing.T) {
	app := startMultiTenantApp(t, withVortexSignIn)
	leftAt := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	justBefore := leftAt.Add(-time.Microsecond)

	t.Run("who left is closed there and their memberships end", func(t *testing.T) {
		p := app.person(t, "beta", uuid.NewString())
		app.identity.activate(p.subject, "galaxy")
		old := p.given(t, justBefore)
		p.leftDone(t, "gone-1", leftAt)
		app.wantActive(t, "beta", p.id, false)
		old.want(t, "after the event", false)
		// Identity's own event, later: the same end result.
		if status, answer := app.deliver(t, "gone-1-changed", p.subject, "", "active"); status != http.StatusOK {
			t.Fatalf("user.changed: %d %s", status, answer)
		}
		app.wantActive(t, "beta", p.id, false)
	})

	t.Run("who returned before the event arrives keeps only what is new", func(t *testing.T) {
		p := app.person(t, "beta", uuid.NewString())
		app.identity.activate(p.subject, "beta")
		p.makeAdmin(t)
		p.exec(t, `UPDATE users SET created_at = $1, role_granted_at = $2 WHERE id = $3`,
			leftAt.Add(-24*time.Hour), justBefore, p.id.String())
		old, atOnce := p.given(t, justBefore), p.given(t, leftAt)
		// An admin sets a project role again after the return: that is a new grant,
		// whichever of the two ways it is done.
		projects := pgRepo.NewProjectRepository(app.dbs["beta"])
		byUser, byMember := p.given(t, justBefore), p.given(t, justBefore)
		if err := projects.UpdateMemberRole(t.Context(), byUser.project, p.id, p.role(t, "PROJECT_MANAGER")); err != nil {
			t.Fatal(err)
		}
		member, err := projects.FindMember(t.Context(), byMember.project, p.id)
		if err != nil {
			t.Fatal(err)
		}
		if err := projects.UpdateMemberRoleByMemberID(t.Context(), member.ID, p.role(t, "PROJECT_MANAGER")); err != nil {
			t.Fatal(err)
		}
		old.want(t, "before the event", true)

		p.leftDone(t, "back-1", leftAt)
		app.wantActive(t, "beta", p.id, true)
		old.want(t, "given before leaving", false)
		atOnce.want(t, "given at that moment", true)
		for how, g := range map[string]grants{"by user": byUser, "by member": byMember} {
			if !g.membershipOpen(t) {
				t.Errorf("a project role set %s after the return was taken away", how)
			}
		}
		if got := p.globalRole(t); got != userdom.RoleUser {
			t.Errorf("global role from before leaving: %s", got)
		}

		// Joining the same project again and a new global role outlive a repeat.
		p.join(t, old.project)
		p.makeAdmin(t)
		p.leftDone(t, "back-1", leftAt)
		if !old.membershipOpen(t) {
			t.Error("a repeat ended a membership given after the return")
		}
		if got := p.globalRole(t); got != userdom.RoleAdmin {
			t.Errorf("a repeat took a global role given after the return: now %s", got)
		}
		atOnce.want(t, "after the repeat", true)
	})

	t.Run("left twice, in whatever order the events arrive", func(t *testing.T) {
		second := leftAt.Add(20 * time.Minute)
		for name, order := range map[string][]time.Time{
			"in order": {leftAt, second}, "reversed": {second, leftAt},
		} {
			t.Run(name, func(t *testing.T) {
				p := app.person(t, "beta", uuid.NewString())
				app.identity.activate(p.subject, "beta")
				first, between, last := p.given(t, justBefore), p.given(t, leftAt.Add(time.Minute)), p.given(t, second)
				for _, at := range order {
					p.leftDone(t, uuid.NewString(), at)
				}
				first.want(t, "first stay", false)
				between.want(t, "second stay", false)
				last.want(t, "third stay", true)
			})
		}
	})

	t.Run("nothing changes in another company", func(t *testing.T) {
		subject := uuid.NewString()
		beta, gamma, primary := app.person(t, "beta", subject), app.person(t, "gamma", subject), app.person(t, "galaxy", subject)
		app.identity.activate(subject, "beta", "gamma", "galaxy")
		inBeta, inGamma, inPrimary := beta.given(t, justBefore), gamma.given(t, justBefore), primary.given(t, justBefore)
		beta.leftDone(t, "two-1", leftAt)
		inBeta.want(t, "beta", false)
		inGamma.want(t, "gamma", true)
		inPrimary.want(t, "galaxy", true)
	})

	t.Run("a failure halfway changes nothing and the next delivery finishes", func(t *testing.T) {
		p := app.person(t, "beta", uuid.NewString())
		app.identity.activate(p.subject, "beta")
		old := p.given(t, justBefore)
		p.exec(t, `REVOKE UPDATE ON project_members FROM `+webhookAppRole) // the step after the keys
		status, confirmed := p.left(t, "half-1", leftAt)
		p.exec(t, `GRANT UPDATE ON project_members TO `+webhookAppRole)
		if status < 500 || confirmed != "" {
			t.Errorf("a failed event was answered %d, confirmed %q", status, confirmed)
		}
		old.want(t, "after the failure", true)
		p.leftDone(t, "half-1", leftAt)
		old.want(t, "after the next delivery", false)
	})

	t.Run("while identity does not answer nothing changes", func(t *testing.T) {
		p := app.person(t, "beta", uuid.NewString())
		app.identity.activate(p.subject, "beta")
		old := p.given(t, justBefore)
		app.identity.setDown(true)
		status, confirmed := p.left(t, "down-1", leftAt)
		app.identity.setDown(false)
		if status < 500 || confirmed != "" {
			t.Errorf("answered %d, confirmed %q", status, confirmed)
		}
		old.want(t, "after the refusal", true)
	})

	t.Run("nothing to end is confirmed too", func(t *testing.T) {
		stranger := person{app: app, tenant: "beta", subject: uuid.NewString()}
		stranger.leftDone(t, "none-1", leftAt)
		stranger.tenant = "elsewhere"
		stranger.leftDone(t, "none-2", leftAt)
	})

	t.Run("a service account is never touched", func(t *testing.T) {
		p := app.person(t, "beta", uuid.NewString())
		p.exec(t, `UPDATE users SET is_service = TRUE WHERE id = $1`, p.id.String())
		old := p.given(t, justBefore)
		app.identity.activate(p.subject, "galaxy")
		p.leftDone(t, "service-1", leftAt)
		app.wantActive(t, "beta", p.id, true)
		old.want(t, "service account", true)
	})

	t.Run("an account an admin closed keeps its reason and loses the old grants", func(t *testing.T) {
		p := app.person(t, "beta", uuid.NewString())
		app.identity.activate(p.subject, "beta")
		old := p.given(t, justBefore)
		users := pgRepo.NewUserRepository(app.dbs["beta"])
		if err := users.Delete(t.Context(), p.id); err != nil {
			t.Fatal(err)
		}
		p.leftDone(t, "closed-1", leftAt)
		u, err := users.FindByOIDCSubIncludingDeleted(t.Context(), p.subject)
		if err != nil || u.DeletedAt == nil || u.DeactivationReason != userdom.DeactivatedByAdmin {
			t.Fatalf("account %+v, err %v", u, err)
		}
		if err := users.Reactivate(t.Context(), p.id); err != nil {
			t.Fatal(err)
		}
		old.want(t, "reopened by an admin", false)
	})
}
