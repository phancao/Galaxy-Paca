package plugin

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/platform/authz"
)

func TestPluginTopic(t *testing.T) {
	const name = "com.paca.bdd"
	for given, want := range map[string]string{
		"scenario_created":                     "plugin.com.paca.bdd.scenario_created",
		"scenario.created":                     "plugin.com.paca.bdd.scenario.created",
		"com.paca.bdd.scenario_created":        "plugin.com.paca.bdd.scenario_created",
		"plugin.com.paca.bdd.scenario_created": "plugin.com.paca.bdd.scenario_created",
		"tasks_done":                           "plugin.com.paca.bdd.tasks_done",
	} {
		if got, err := pluginTopic(name, given); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", given, got, err, want)
		}
	}
	for _, given := range []string{
		"", ".", "a..b", "a b", "a\n", "task.updated", "task", "workflow.assigned", "notification.created",
		"github.pr.linked", "agent.message", "plugin.com.paca.other.x", "com.paca.bdd.task.updated",
		"plugin.com.paca.bdd.", strings.Repeat("a", maxPluginTopicLength+1),
	} {
		if got, err := pluginTopic(name, given); err == nil {
			t.Errorf("%q was accepted as %q", given, got)
		}
	}
}

// accountStore gives the account everything and the agent one permission.
type accountStore struct{ agentID, projectID uuid.UUID }

func (accountStore) ListGlobalPermissions(context.Context, uuid.UUID) ([]authz.Permission, error) {
	return []authz.Permission{authz.PermissionAll}, nil
}

func (accountStore) ListProjectPermissions(context.Context, uuid.UUID, uuid.UUID) ([]authz.Permission, error) {
	return nil, nil
}

func (s accountStore) ListAgentProjectPermissions(_ context.Context, agentID, projectID uuid.UUID) ([]authz.Permission, error) {
	if agentID == s.agentID && projectID == s.projectID {
		return []authz.Permission{authz.PermissionTasksRead}, nil
	}
	return nil, nil
}

func TestCallerHolds_AgentIsJudgedByItsOwnPermissions(t *testing.T) {
	agentID, projectID, otherProject := uuid.New(), uuid.New(), uuid.New()
	r := &Runtime{services: HostServices{Authorizer: authz.NewAuthorizer(accountStore{agentID, projectID})}}
	agent := &HTTPRequest{UserID: uuid.NewString(), AgentID: agentID}
	account := &HTTPRequest{UserID: agent.UserID}

	for _, c := range []struct {
		what       string
		req        *HTTPRequest
		projectID  uuid.UUID
		permission authz.Permission
		want       bool
	}{
		{"agent, its own permission", agent, projectID, authz.PermissionTasksRead, true},
		{"agent, another permission", agent, projectID, authz.PermissionProjectMembersRead, false},
		{"agent, another project", agent, otherProject, authz.PermissionTasksRead, false},
		{"the account itself", account, projectID, authz.PermissionProjectMembersRead, true},
		{"nobody", &HTTPRequest{}, projectID, authz.PermissionTasksRead, false},
	} {
		got, err := r.callerHolds(t.Context(), c.req, &c.projectID, c.permission)
		if err != nil || got != c.want {
			t.Errorf("%s: %v, %v; want %v", c.what, got, err, c.want)
		}
	}
}
