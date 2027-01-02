package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/platform/authz"
)

// What a plugin may reach of the core data is decided per call, by the host: the
// one project the call belongs to, and there only what its caller may do. An id
// the plugin passes in selects within that and never widens it.

// errNotFound is the answer for everything outside the call's scope, so that it
// looks the same as something that does not exist.
var errNotFound = errors.New("not found")

// eventScopeKey carries an eventScope while a plugin handles an event.
type eventScopeKey struct{}

// eventScope is the project an event was recorded in; nil for an event that
// belongs to no project.
type eventScope struct{ projectID *uuid.UUID }

// withEventScope confines the handling of one event to the project the host
// recorded it in. The payload is the host's own record, not a plugin's.
func withEventScope(ctx context.Context, payload []byte) context.Context {
	var event struct {
		ProjectID uuid.UUID `json:"project_id"`
	}
	scope := eventScope{}
	if err := json.Unmarshal(payload, &event); err == nil && event.ProjectID != uuid.Nil {
		scope.projectID = &event.ProjectID
	}
	return context.WithValue(ctx, eventScopeKey{}, scope)
}

// callScope returns the project the running call belongs to. req is nil while an
// event is handled. Init, Shutdown and requests without a project have none.
func callScope(ctx context.Context) (projectID uuid.UUID, req *HTTPRequest, ok bool) {
	if event, isEvent := ctx.Value(eventScopeKey{}).(eventScope); isEvent {
		if event.projectID == nil {
			return uuid.Nil, nil, false
		}
		return *event.projectID, nil, true
	}
	req, _ = ctx.Value(pluginRequestKey{}).(*HTTPRequest)
	if req == nil {
		return uuid.Nil, nil, false
	}
	projectID, err := uuid.Parse(req.ProjectID)
	return projectID, req, err == nil && projectID != uuid.Nil
}

// callerHolds reports whether the caller of req holds permission, in projectID
// or, when that is nil, globally. It resolves the actor the way the route
// middleware does: inside a project an agent has its own permissions, not those
// of the account it signs in with.
func (r *Runtime) callerHolds(ctx context.Context, req *HTTPRequest, projectID *uuid.UUID, permission authz.Permission) (bool, error) {
	if r.services.Authorizer == nil {
		return false, nil
	}
	if req.AgentID != uuid.Nil && projectID != nil {
		return r.services.Authorizer.HasPermissionsForAgent(ctx, req.AgentID, *projectID, permission)
	}
	userID, err := uuid.Parse(req.UserID)
	if err != nil {
		return false, nil // nobody is signed in
	}
	return r.services.Authorizer.HasPermissions(ctx, userID, projectID, permission)
}

// authorizeProject returns the project of the running call if its caller holds
// permission there now, and errNotFound otherwise. An event has no caller: the
// plugin may use the project the event happened in, as long as it exists.
func (r *Runtime) authorizeProject(ctx context.Context, permission authz.Permission) (uuid.UUID, error) {
	projectID, req, ok := callScope(ctx)
	if !ok || r.services.DB == nil {
		return uuid.Nil, errNotFound
	}
	if req != nil {
		allowed, err := r.callerHolds(ctx, req, &projectID, permission)
		if err != nil {
			return uuid.Nil, err
		}
		if !allowed {
			return uuid.Nil, errNotFound
		}
	}
	var exists bool
	if err := r.services.DB.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM projects WHERE id = $1 AND deleted_at IS NULL)`, projectID).Scan(&exists); err != nil {
		return uuid.Nil, err
	}
	if !exists {
		return uuid.Nil, errNotFound
	}
	return projectID, nil
}

// authorizeProjectID is authorizeProject for a call that names a project: it has
// to be the call's own.
func (r *Runtime) authorizeProjectID(ctx context.Context, asked string, permission authz.Permission) (uuid.UUID, error) {
	askedID, err := uuid.Parse(asked)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid project id: %w", err)
	}
	projectID, err := r.authorizeProject(ctx, permission)
	if err != nil {
		return uuid.Nil, err
	}
	if projectID != askedID {
		return uuid.Nil, errNotFound
	}
	return projectID, nil
}

// pluginTopicRE is the form of the name a plugin gives one of its own events.
var pluginTopicRE = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

const maxPluginTopicLength = 200

// coreTopicNamespaces are the first segments of the application's own events.
// Every plugin event gets a prefix of its own anyway; refusing these tells the
// author instead of recording something under a name they did not mean.
var coreTopicNamespaces = []string{
	"agent", "auth", "comment", "doc", "github", "notification", "plugin",
	"project", "sprint", "task", "user", "workflow",
}

// pluginTopic returns the full name of a plugin's event or activity type,
// plugin.<plugin name>.<name>. The plugin may pass the name alone or with its
// own prefix; it cannot name an event of the application or of another plugin.
func pluginTopic(pluginName, name string) (string, error) {
	prefix := "plugin." + pluginName + "."
	name = strings.TrimPrefix(strings.TrimPrefix(name, prefix), pluginName+".")
	if len(name) > maxPluginTopicLength || !pluginTopicRE.MatchString(name) {
		return "", errors.New("event name must be letters, digits, '-' and '_' separated by dots")
	}
	if first, _, _ := strings.Cut(name, "."); slices.Contains(coreTopicNamespaces, first) {
		return "", fmt.Errorf("event name %q belongs to the application; use a name of the plugin's own", name)
	}
	return prefix + name, nil
}
