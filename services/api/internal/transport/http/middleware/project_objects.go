package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/apierr"
	agentdom "github.com/Paca-AI/api/internal/domain/agent"
	attachmentdom "github.com/Paca-AI/api/internal/domain/attachment"
	componentdom "github.com/Paca-AI/api/internal/domain/component"
	projectdom "github.com/Paca-AI/api/internal/domain/project"
	projectobjectdom "github.com/Paca-AI/api/internal/domain/projectobject"
	sprintdom "github.com/Paca-AI/api/internal/domain/sprint"
	taskdom "github.com/Paca-AI/api/internal/domain/task"
	versiondom "github.com/Paca-AI/api/internal/domain/version"
	wikispacedom "github.com/Paca-AI/api/internal/domain/wikispace"
	workflowdom "github.com/Paca-AI/api/internal/domain/workflow"
	worklogdom "github.com/Paca-AI/api/internal/domain/worklog"
	"github.com/Paca-AI/api/internal/platform/authz"
	"github.com/Paca-AI/api/internal/transport/http/presenter"
)

// This file is the single place that answers ADR-039 A2 for project routes:
// every object a request names — in the path, the query or the body — must
// belong to the project in the path, and a child object must belong to the
// parent in the path. Anything else is answered exactly like an object that
// does not exist.
//
// The permission middleware says what the caller may do in the project; it
// cannot say whether the other ids are in that project. Handlers and services
// may check again, but no route relies on them to.

// projectIDParam is the path parameter that names the project.
const projectIDParam = "projectId"

// objectRule says what one named id must be.
type objectRule struct {
	kind projectobjectdom.Kind
	// parentParam is the path parameter naming the parent object, for kinds
	// that belong to another object rather than to the project directly.
	parentParam string
	// opaqueID marks ids that are not UUIDs.
	opaqueID bool
	// enforcedBy names where the check lives when it cannot be answered from
	// the database here.
	enforcedBy string
}

// pathRules maps a path parameter to its rule.
var pathRules = map[string]objectRule{
	"memberId":       {kind: projectobjectdom.KindMember},
	"roleId":         {kind: projectobjectdom.KindRole},
	"typeId":         {kind: projectobjectdom.KindTaskType},
	"statusId":       {kind: projectobjectdom.KindTaskStatus},
	"fieldId":        {kind: projectobjectdom.KindCustomField},
	"sprintId":       {kind: projectobjectdom.KindSprint},
	"viewId":         {kind: projectobjectdom.KindView},
	"versionId":      {kind: projectobjectdom.KindVersion},
	"componentId":    {kind: projectobjectdom.KindComponent},
	"taskId":         {kind: projectobjectdom.KindTask},
	"workflowId":     {kind: projectobjectdom.KindWorkflow},
	"agentId":        {kind: projectobjectdom.KindAgent},
	"conversationId": {kind: projectobjectdom.KindConversation},

	"commentId":    {kind: projectobjectdom.KindTaskComment, parentParam: "taskId"},
	"linkId":       {kind: projectobjectdom.KindTaskLink, parentParam: "taskId"},
	"worklogId":    {kind: projectobjectdom.KindTaskWorklog, parentParam: "taskId"},
	"attachmentId": {kind: projectobjectdom.KindTaskAttachment, parentParam: "taskId"},
	"nodeId":       {kind: projectobjectdom.KindWorkflowNode, parentParam: "workflowId"},
	"edgeId":       {kind: projectobjectdom.KindWorkflowEdge, parentParam: "workflowId"},
	"ruleId":       {kind: projectobjectdom.KindWorkflowStatusRule, parentParam: "workflowId"},
	"serverId":     {kind: projectobjectdom.KindAgentMCPServer, parentParam: "agentId"},
	"skillId":      {kind: projectobjectdom.KindAgentSkill, parentParam: "agentId"},
	"envVarId":     {kind: projectobjectdom.KindAgentEnvVar, parentParam: "agentId"},
	"sessionId":    {kind: projectobjectdom.KindAgentChatSession, parentParam: "agentId"},

	// A task number only has meaning inside a project: the lookup is by
	// (project, number), so it cannot reach another project's task.
	"taskNumber": {enforcedBy: "lookup by project and number"},
}

// pathRule returns the rule for a parameter of a route. Two names mean
// different things depending on where they appear.
func pathRule(param, pattern string) (objectRule, bool) {
	switch param {
	case "transitionId":
		if strings.Contains(pattern, "{workflowId}") {
			return objectRule{kind: projectobjectdom.KindWorkflowTransition, parentParam: "workflowId"}, true
		}
		return objectRule{kind: projectobjectdom.KindStatusTransition}, true
	case "recordId":
		if strings.Contains(pattern, "{taskId}") {
			return objectRule{kind: projectobjectdom.KindTaskWikiLink, parentParam: "taskId", opaqueID: true}, true
		}
		// Which folder a page sits in is known only to the Wiki.
		return objectRule{enforcedBy: "wiki space service: the page is in the project's own space"}, true
	}
	rule, ok := pathRules[param]
	return rule, ok
}

// bodyRules maps a JSON field of a project write to what it must name. Names
// are matched the way encoding/json matches them: ignoring case.
var bodyRules = map[string]objectRule{
	"task_type_id":       {kind: projectobjectdom.KindTaskType},
	"status_id":          {kind: projectobjectdom.KindTaskStatus},
	"from_status_id":     {kind: projectobjectdom.KindTaskStatus},
	"to_status_id":       {kind: projectobjectdom.KindTaskStatus},
	"next_status_id":     {kind: projectobjectdom.KindTaskStatus},
	"sprint_id":          {kind: projectobjectdom.KindSprint},
	"move_to_sprint_id":  {kind: projectobjectdom.KindSprint},
	"version_id":         {kind: projectobjectdom.KindVersion},
	"component_id":       {kind: projectobjectdom.KindComponent},
	"task_id":            {kind: projectobjectdom.KindReferencedTask},
	"parent_task_id":     {kind: projectobjectdom.KindReferencedTask},
	"target_task_id":     {kind: projectobjectdom.KindReferencedTask},
	"assignee_ids":       {kind: projectobjectdom.KindReferencedMember},
	"reporter_id":        {kind: projectobjectdom.KindReferencedMember},
	"lead_member_id":     {kind: projectobjectdom.KindReferencedMember},
	"assignee_member_id": {kind: projectobjectdom.KindReferencedMember},
	"project_role_id":    {kind: projectobjectdom.KindAssignableRole},
	"source_node_id":     {kind: projectobjectdom.KindWorkflowNode, parentParam: "workflowId"},
	"target_node_id":     {kind: projectobjectdom.KindWorkflowNode, parentParam: "workflowId"},
	"file_id":            {kind: projectobjectdom.KindTaskUpload, parentParam: "taskId"},
	"source_project_id":  {kind: projectobjectdom.KindSourceProject},
}

// bodyFieldsWithoutRule lists id fields of project writes that need no lookup
// here, with the reason. A new id field must go in one of the two maps;
// TestBodyRules_CoverEveryRequestField holds that.
var bodyFieldsWithoutRule = map[string]string{
	"user_id":            "a person of the workspace, not an object of a project",
	"status_ids":         "must be exactly the set of statuses of the project, compared by the repository",
	"view_ids":           "must be exactly the set of views of the sprint or project, compared by the service",
	"upload_id":          "storage session id, compared with the one stored for file_id",
	"record_id":          "wiki page, read from the Wiki as the caller",
	"plugin_manifest_id": "name of a plugin, not an object of a project",
}

// bodyContainers are the fields whose nested objects carry ids of their own.
var bodyContainers = map[string]bool{"items": true}

// maxBodyDepth bounds how deep bodyContainers are followed: an object, its
// list, and the objects in that list.
const maxBodyDepth = 3

// queryRules maps a query parameter to its rule on the routes that load an
// object by it. List filters are not here: they only narrow a query that is
// already limited to the project.
func queryRules(pattern string) map[string]objectRule {
	if strings.Contains(pattern, "/projects/{projectId}/views") {
		return map[string]objectRule{"sprint_id": {kind: projectobjectdom.KindSprint}}
	}
	return nil
}

// notFoundErrors is the answer for each kind, the same one its own service
// gives when the object does not exist.
var notFoundErrors = map[projectobjectdom.Kind]error{
	projectobjectdom.KindMember:             projectdom.ErrMemberNotFound,
	projectobjectdom.KindReferencedMember:   projectdom.ErrMemberNotFound,
	projectobjectdom.KindRole:               projectdom.ErrRoleNotFound,
	projectobjectdom.KindAssignableRole:     projectdom.ErrRoleNotFound,
	projectobjectdom.KindTaskType:           taskdom.ErrTypeNotFound,
	projectobjectdom.KindTaskStatus:         taskdom.ErrStatusNotFound,
	projectobjectdom.KindStatusTransition:   taskdom.ErrTransitionNotFound,
	projectobjectdom.KindCustomField:        taskdom.ErrCustomFieldNotFound,
	projectobjectdom.KindSprint:             sprintdom.ErrSprintNotFound,
	projectobjectdom.KindView:               sprintdom.ErrViewNotFound,
	projectobjectdom.KindVersion:            versiondom.ErrVersionNotFound,
	projectobjectdom.KindComponent:          componentdom.ErrComponentNotFound,
	projectobjectdom.KindTask:               taskdom.ErrTaskNotFound,
	projectobjectdom.KindReferencedTask:     taskdom.ErrTaskNotFound,
	projectobjectdom.KindWorkflow:           workflowdom.ErrNotFound,
	projectobjectdom.KindAgent:              agentdom.ErrAgentNotFound,
	projectobjectdom.KindConversation:       agentdom.ErrConversationNotFound,
	projectobjectdom.KindTaskComment:        taskdom.ErrActivityNotFound,
	projectobjectdom.KindTaskLink:           taskdom.ErrTaskLinkNotFound,
	projectobjectdom.KindTaskWikiLink:       wikispacedom.ErrLinkNotFound,
	projectobjectdom.KindTaskWorklog:        worklogdom.ErrWorklogNotFound,
	projectobjectdom.KindTaskAttachment:     attachmentdom.ErrAttachmentNotFound,
	projectobjectdom.KindTaskUpload:         attachmentdom.ErrFileNotFound,
	projectobjectdom.KindWorkflowNode:       workflowdom.ErrNodeNotFound,
	projectobjectdom.KindWorkflowEdge:       workflowdom.ErrEdgeNotFound,
	projectobjectdom.KindWorkflowStatusRule: workflowdom.ErrStatusRuleNotFound,
	projectobjectdom.KindWorkflowTransition: workflowdom.ErrStatusTransitionNotFound,
	projectobjectdom.KindAgentMCPServer:     agentdom.ErrMCPServerNotFound,
	projectobjectdom.KindAgentSkill:         agentdom.ErrSkillNotFound,
	projectobjectdom.KindAgentEnvVar:        agentdom.ErrEnvVarNotFound,
	projectobjectdom.KindAgentChatSession:   agentdom.ErrChatSessionNotFound,
	projectobjectdom.KindSourceProject:      projectdom.ErrNotFound,
}

// sourceProjectPermissions is what reading another project's configuration
// takes: the same rights as opening that project and its task settings.
var sourceProjectPermissions = []authz.Permission{authz.PermissionProjectsRead, authz.PermissionTasksRead}

// ProjectObjectGuard checks the objects named by project routes.
type ProjectObjectGuard struct {
	objects    projectobjectdom.Repository
	authorizer *authz.Authorizer
}

// NewProjectObjectGuard returns a guard. Without a repository every request
// that names an object is refused.
func NewProjectObjectGuard(objects projectobjectdom.Repository, authorizer *authz.Authorizer) *ProjectObjectGuard {
	return &ProjectObjectGuard{objects: objects, authorizer: authorizer}
}

// namedRule is a rule with the parameter or field it applies to.
type namedRule struct {
	name string
	objectRule
}

var routeParamPattern = regexp.MustCompile(`\{([^}:]+)(:[^}]*)?\}`)

// routeRules resolves the rules of a route pattern, in path order so that a
// parent is always checked before its child. A parameter without a rule is an
// error: a route nobody decided about must not be served.
func routeRules(pattern string) ([]namedRule, error) {
	params := routeParamPattern.FindAllStringSubmatch(pattern, -1)
	if len(params) == 0 || params[0][1] != projectIDParam {
		return nil, fmt.Errorf("route %s: the first parameter must be %s", pattern, projectIDParam)
	}
	seen := map[string]bool{projectIDParam: true}
	rules := make([]namedRule, 0, len(params)-1)
	for _, match := range params[1:] {
		param := match[1]
		rule, ok := pathRule(param, pattern)
		if !ok {
			return nil, fmt.Errorf("route %s: no ownership rule for parameter %s", pattern, param)
		}
		if rule.parentParam != "" && !seen[rule.parentParam] {
			return nil, fmt.Errorf("route %s: %s needs %s earlier in the path", pattern, param, rule.parentParam)
		}
		seen[param] = true
		rules = append(rules, namedRule{name: param, objectRule: rule})
	}
	return rules, nil
}

// ForRoute returns the middleware for one project route, given its full
// pattern. It must run after the route's permission check, so that a caller
// without access to the project learns nothing about its objects.
func (g *ProjectObjectGuard) ForRoute(pattern string) (func(http.Handler) http.Handler, error) {
	rules, err := routeRules(pattern)
	if err != nil {
		return nil, err
	}
	fromQuery := queryRules(pattern)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := g.check(r, rules, fromQuery); err != nil {
				presenter.Error(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

func (g *ProjectObjectGuard) check(r *http.Request, rules []namedRule, fromQuery map[string]objectRule) error {
	projectID, err := uuid.Parse(chi.URLParam(r, projectIDParam))
	if err != nil {
		return apierr.New(apierr.CodeBadRequest, "invalid project id")
	}
	for _, rule := range rules {
		if rule.enforcedBy != "" {
			continue
		}
		id := chi.URLParam(r, rule.name)
		if !rule.opaqueID {
			parsed, err := uuid.Parse(id)
			if err != nil {
				return apierr.New(apierr.CodeBadRequest, "invalid "+rule.name)
			}
			id = parsed.String()
		}
		if err := g.require(r, projectID, rule.objectRule, []string{id}); err != nil {
			return err
		}
	}
	if len(fromQuery) > 0 {
		query := r.URL.Query()
		for name, rule := range fromQuery {
			ids := parseIDs(query[name])
			if err := g.require(r, projectID, rule, ids); err != nil {
				return err
			}
		}
	}
	return g.checkBody(r, projectID)
}

// checkBody checks the ids a write names in its JSON body, then hands the
// unread body on. A body that is not valid JSON is left to the handler, which
// decodes it the same way and refuses it.
func (g *ProjectObjectGuard) checkBody(r *http.Request, projectID uuid.UUID) error {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions ||
		r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	var read bytes.Buffer
	var body json.RawMessage
	decodeErr := json.NewDecoder(io.TeeReader(r.Body, &read)).Decode(&body)
	r.Body = &replayedBody{Reader: io.MultiReader(&read, r.Body), Closer: r.Body}
	if decodeErr != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(decodeErr, &tooLarge) {
			return apierr.New(apierr.CodePayloadTooLarge, "request body is too large")
		}
		return nil
	}

	named := make(map[string][]string)
	collectBodyIDs(body, maxBodyDepth, named)
	fields := make([]string, 0, len(named))
	for field := range named {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		if err := g.require(r, projectID, bodyRules[field], named[field]); err != nil {
			return err
		}
	}
	return nil
}

type replayedBody struct {
	io.Reader
	io.Closer
}

// collectBodyIDs gathers the ids under every field that has a rule. It keeps
// every occurrence of a repeated field, because which one a handler ends up
// with depends on the field's type.
func collectBodyIDs(raw json.RawMessage, depth int, named map[string][]string) {
	if depth == 0 {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil {
		return
	}
	switch start {
	case json.Delim('['):
		for dec.More() {
			var item json.RawMessage
			if dec.Decode(&item) != nil {
				return
			}
			collectBodyIDs(item, depth-1, named)
		}
	case json.Delim('{'):
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return
			}
			var value json.RawMessage
			if dec.Decode(&value) != nil {
				return
			}
			name, _ := key.(string)
			if field, ok := bodyRuleField(name); ok {
				named[field] = mergeIDs(named[field], decodeIDs(value))
			} else if isBodyContainer(name) {
				collectBodyIDs(value, depth-1, named)
			}
		}
	}
}

func bodyRuleField(name string) (string, bool) {
	if _, ok := bodyRules[name]; ok {
		return name, true
	}
	for field := range bodyRules {
		if strings.EqualFold(field, name) {
			return field, true
		}
	}
	return "", false
}

func isBodyContainer(name string) bool {
	for field := range bodyContainers {
		if strings.EqualFold(field, name) {
			return true
		}
	}
	return false
}

// decodeIDs reads one id or a list of ids, with the same decoding the handlers
// use. A value that is neither is refused by the handler's own decoding.
func decodeIDs(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return parseIDs([]string{one})
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		return parseIDs(many)
	}
	return nil
}

// parseIDs returns the distinct ids among values in canonical form. Values
// that are not UUIDs are left for the handler to refuse; the nil UUID is how
// handlers spell "not given".
func parseIDs(values []string) []string {
	var ids []string
	for _, value := range values {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil {
			continue
		}
		ids = mergeIDs(ids, []string{id.String()})
	}
	return ids
}

func mergeIDs(into, more []string) []string {
	seen := make(map[string]bool, len(into)+len(more))
	for _, id := range into {
		seen[id] = true
	}
	for _, id := range more {
		if !seen[id] {
			seen[id] = true
			into = append(into, id)
		}
	}
	return into
}

// require answers nil when every id satisfies the rule.
func (g *ProjectObjectGuard) require(r *http.Request, projectID uuid.UUID, rule objectRule, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if g.objects == nil {
		return apierr.New(apierr.CodeInternalError, "project object checks not configured")
	}
	query := projectobjectdom.Query{Kind: rule.kind, ProjectID: projectID, IDs: ids}
	if rule.parentParam != "" {
		parentID, err := uuid.Parse(chi.URLParam(r, rule.parentParam))
		if err != nil {
			// The field means nothing on this route, or the path is malformed.
			return notFoundErrors[rule.kind]
		}
		query.ParentID = parentID
	}
	if rule.kind.OwnedByCaller() {
		query.Caller = CallerFromRequest(r)
	}
	belongs, err := g.objects.AllBelong(r.Context(), query)
	if err != nil {
		return err
	}
	if belongs && rule.kind == projectobjectdom.KindSourceProject {
		belongs, err = g.callerCanReadProjects(r, ids)
		if err != nil {
			return err
		}
	}
	if !belongs {
		return notFoundErrors[rule.kind]
	}
	return nil
}

// CallerFromRequest returns who is behind r. An agent is itself, never the
// person whose key it uses; a visitor is the zero Caller.
func CallerFromRequest(r *http.Request) projectobjectdom.Caller {
	if agentID, isAgent := AgentIDFromRequest(r); isAgent {
		return projectobjectdom.Caller{ID: agentID, IsAgent: true}
	}
	claims := ClaimsFrom(r)
	if claims == nil {
		return projectobjectdom.Caller{}
	}
	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return projectobjectdom.Caller{}
	}
	return projectobjectdom.Caller{ID: userID}
}

// callerCanReadProjects reports whether the caller holds
// sourceProjectPermissions in every one of the projects.
func (g *ProjectObjectGuard) callerCanReadProjects(r *http.Request, ids []string) (bool, error) {
	claims := ClaimsFrom(r)
	if claims == nil || g.authorizer == nil {
		return false, nil
	}
	agentID, isAgent := AgentIDFromRequest(r)
	for _, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil {
			return false, nil
		}
		var allowed bool
		if isAgent {
			allowed, err = g.authorizer.HasPermissionsForAgent(r.Context(), agentID, id, sourceProjectPermissions...)
		} else {
			userID, parseErr := uuid.Parse(claims.Subject)
			if parseErr != nil {
				return false, nil
			}
			allowed, err = g.authorizer.HasPermissions(r.Context(), userID, &id, sourceProjectPermissions...)
		}
		if err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

// DescribeRoute lists, for documentation and tests, what the guard checks on a
// route: one line per path parameter and query parameter.
func DescribeRoute(pattern string) ([]string, error) {
	rules, err := routeRules(pattern)
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, len(rules))
	for _, rule := range rules {
		lines = append(lines, rule.name+": "+rule.describe())
	}
	for name, rule := range queryRules(pattern) {
		lines = append(lines, "?"+name+": "+rule.describe())
	}
	return lines, nil
}

// DescribeBodyFields lists the body fields checked on every project write.
func DescribeBodyFields() []string {
	lines := make([]string, 0, len(bodyRules))
	for name, rule := range bodyRules {
		lines = append(lines, name+": "+rule.describe())
	}
	sort.Strings(lines)
	return lines
}

func (rule objectRule) describe() string {
	if rule.enforcedBy != "" {
		return rule.enforcedBy
	}
	return string(rule.kind)
}
