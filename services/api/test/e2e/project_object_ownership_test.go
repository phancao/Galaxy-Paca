package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	globalroledom "github.com/Paca-AI/api/internal/domain/globalrole"
)

// These tests hold ADR-039 A2 on project routes with two people who each own
// one project: whatever object a request names must belong to the project in
// the path, and a child object to the parent in the path. Anything else gets
// the answer a missing object gets.

const projectRoutePrefix = "/api/v1/projects/{projectId}"

var pathParam = regexp.MustCompile(`\{([^}]+)\}`)

type ownerClient struct {
	env     *e2eEnv
	client  *http.Client
	token   string
	agentID string // set when an agent of the project is calling, not a person
}

// agentOf is the first agent of a project calling for itself, the way the
// agent service does.
func agentOf(env *e2eEnv, project projectObjects) ownerClient {
	return ownerClient{env: env, client: &http.Client{Timeout: 30 * time.Second}, agentID: project.params["agentId"]}
}

// anonymousCaller has no session and no key.
func anonymousCaller(env *e2eEnv) ownerClient {
	return ownerClient{env: env, client: &http.Client{Timeout: 30 * time.Second}}
}

// call sends one request and returns the status and the body without its
// request id, so that two answers can be compared.
func (o ownerClient) call(t *testing.T, method, path string, body any) (int, string) {
	t.Helper()
	var payload *bytes.Buffer
	switch b := body.(type) {
	case nil:
	case string:
		payload = bytes.NewBufferString(b)
	default:
		payload = jsonBody(t, b)
	}
	req := mustRequest(o.env.ctx, t, method, o.env.base+path, payload)
	req.Header.Set("Content-Type", "application/json")
	if o.token != "" {
		req.Header.Set("Authorization", "Bearer "+o.token)
	}
	if o.agentID != "" {
		req.Header.Set("X-API-Key", e2eAgentKey)
		req.Header.Set("X-Agent-ID", o.agentID)
	}
	resp := mustDo(t, o.client, req)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		return resp.StatusCode, string(raw)
	}
	delete(fields, "request_id")
	clean, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("encode %s %s: %v", method, path, err)
	}
	return resp.StatusCode, string(clean)
}

// projectObjects holds the path parameters of one project, plus a second task,
// workflow and agent whose children must not be reachable through the first.
type projectObjects struct {
	params   map[string]string
	siblings map[string]string // child parameter → child of the second parent
	uploads  [2]string         // files being uploaded to the first and second task
	nodes    [2]string         // two nodes of the first workflow
}

func seedProjectOwner(t *testing.T, env *e2eEnv, username string) ownerClient {
	t.Helper()
	const password = "ownerpass1!"
	seedUser(t, env, username, password, username)
	person, err := env.userRepo.FindByUsername(env.ctx, username)
	if err != nil {
		t.Fatalf("find %s: %v", username, err)
	}
	roleName := "PROJECT_OWNER_" + uuid.NewString()
	if err := env.roleRepo.Create(env.ctx, &globalroledom.GlobalRole{
		ID: uuid.New(), Name: roleName,
		Permissions: map[string]any{"projects.create": true},
		CreatedAt:   time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	assignGlobalRolesByName(t, env, username, roleName)
	client, token := projectAdminLogin(t, env, username, password)
	// The Wiki is only called for people it can be told about. Linked after the
	// sign-in, because a linked account has no password (SPA-19168).
	if err := env.userRepo.SetOIDCIdentity(env.ctx, person.ID, username+"@example.test", "sub-"+username); err != nil {
		t.Fatalf("link %s to Identity: %v", username, err)
	}
	return ownerClient{env: env, client: client, token: token}
}

// seedProjectObjects creates a project owned by o with one of every object a
// project route can name.
func seedProjectObjects(t *testing.T, o ownerClient, name string) projectObjects {
	t.Helper()
	env := o.env
	projectID := createProjectViaAPI(t, env, o.client, o.token, name, "")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := env.db.ExecContext(env.ctx, query, args...); err != nil {
			t.Fatalf("seed %s: %v\n%s", name, err, query)
		}
	}
	add := func(table, columns string, values ...any) string {
		t.Helper()
		id := uuid.NewString()
		marks := make([]string, 0, len(values)+1)
		for i := 0; i <= len(values); i++ {
			marks = append(marks, fmt.Sprintf("$%d", i+1))
		}
		exec(fmt.Sprintf(`INSERT INTO %s (id, %s) VALUES (%s)`, table, columns, strings.Join(marks, ", ")),
			append([]any{id}, values...)...)
		return id
	}
	var memberID string
	if err := env.db.GetContext(env.ctx, &memberID, `SELECT id FROM project_members WHERE project_id = $1`, projectID); err != nil {
		t.Fatalf("find owner membership: %v", err)
	}

	var ownerRoleID string
	if err := env.db.GetContext(env.ctx, &ownerRoleID, `SELECT project_role_id FROM project_members WHERE id = $1`, memberID); err != nil {
		t.Fatalf("find owner role: %v", err)
	}

	p := map[string]string{"projectId": projectID}
	siblings := map[string]string{}
	p["roleId"] = add("project_roles", "project_id, role_name, permissions", projectID, "extra", `{}`)
	otherUser := "extra-" + uuid.NewString()
	seedUser(t, env, otherUser, "extrapass1!", otherUser)
	extra, err := env.userRepo.FindByUsername(env.ctx, otherUser)
	if err != nil {
		t.Fatalf("find extra user: %v", err)
	}
	p["memberId"] = add("project_members", "project_id, user_id, project_role_id", projectID, extra.ID.String(), p["roleId"])
	p["typeId"] = add("task_types", "project_id, name", projectID, "seeded type")
	p["statusId"] = add("task_statuses", "project_id, name, position, category", projectID, "seeded status", 90, "todo")
	otherStatus := add("task_statuses", "project_id, name, position, category", projectID, "other status", 91, "todo")
	p["fieldId"] = add("custom_field_definitions", "project_id, field_key, display_name, field_type", projectID, "seeded", "Seeded", "text")
	p["sprintId"] = add("sprints", "project_id, name", projectID, name+" sprint")
	p["viewId"] = add("sprint_views", "project_id, sprint_id, name", projectID, p["sprintId"], name+" view")
	add("sprint_views", "project_id, sprint_id, name", projectID, p["sprintId"], name+" second view")
	p["versionId"] = add("versions", "project_id, name", projectID, name+" version")
	p["componentId"] = add("components", "project_id, name", projectID, name+" component")

	task := func(number int, title string) string {
		return add("tasks", "project_id, title, task_number, sprint_id", projectID, title, number, p["sprintId"])
	}
	tasks := [3]string{task(9001, name+" first task"), task(9002, name+" second task"), task(9003, name+" third task")}
	p["taskId"], p["taskNumber"] = tasks[0], "9001"
	var uploads [2]string
	for i, children := range []map[string]string{p, siblings} {
		children["commentId"] = add("task_activities", "task_id, actor_id, activity_type, content",
			tasks[i], memberID, "comment", `{"text":"`+name+` comment"}`)
		children["linkId"] = add("task_links", "source_task_id, target_task_id, link_type", tasks[i+1], tasks[(i+2)%3], "relates_to")
		children["worklogId"] = add("task_worklogs", "task_id, member_id, minutes", tasks[i], memberID, 5)
		record := uuid.NewString()
		add("task_wiki_links", "task_id, wiki_record_id, title", tasks[i], record, name+" page")
		children["recordId"] = record
		file := add("files", "storage_key, bucket, file_name, upload_status", "tasks/"+uuid.NewString(), "bucket", name+".txt", "uploaded")
		children["attachmentId"] = add("task_attachments", "task_id, file_id", tasks[i], file)
		uploads[i] = uuid.NewString()
		exec(`INSERT INTO files (id, storage_key, bucket, file_name) VALUES ($1, $2, 'bucket', 'pending.txt')`,
			uploads[i], "tasks/"+tasks[i]+"/"+uploads[i]+"/pending.txt")
	}
	// The links above start at the second and third task; give the first task its
	// own and leave the sibling one between the other two.
	p["linkId"] = add("task_links", "source_task_id, target_task_id, link_type", tasks[0], tasks[1], "blocks")
	siblings["linkId"] = add("task_links", "source_task_id, target_task_id, link_type", tasks[1], tasks[2], "duplicates")

	var nodes [2]string
	for i, children := range []map[string]string{p, siblings} {
		workflow := add("workflows", "project_id, name", projectID, fmt.Sprintf("%s workflow %d", name, i))
		if i == 0 {
			p["workflowId"] = workflow
		}
		from := add("workflow_nodes", "workflow_id, task_id", workflow, tasks[0])
		to := add("workflow_nodes", "workflow_id, task_id", workflow, tasks[1])
		if i == 0 {
			nodes = [2]string{from, to}
		}
		children["nodeId"] = from
		children["edgeId"] = add("workflow_edges", "workflow_id, source_node_id, target_node_id", workflow, from, to)
		children["ruleId"] = add("workflow_status_rules", "workflow_id, status_id, assignee_member_id", workflow, p["statusId"], memberID)
		children["transitionId"] = add("workflow_status_transitions", "workflow_id, status_id, next_status_id", workflow, p["statusId"], otherStatus)
	}
	p["statusTransitionId"] = add("status_transitions", "project_id, from_status_id, to_status_id", projectID, p["statusId"], otherStatus)

	for i, children := range []map[string]string{p, siblings} {
		agent := add("agents", "project_id, name, handle, llm_provider, llm_model, llm_api_key_secret, llm_base_url",
			projectID, name+" agent", fmt.Sprintf("agent-%d", i), "provider", "model", "secret", "http://llm.invalid")
		if i == 0 {
			p["agentId"] = agent
			// The agent holds the owner's role, so that only the object checks
			// can refuse what it asks for.
			add("project_members", "project_id, agent_id, member_type, project_role_id", projectID, agent, "agent", ownerRoleID)
		}
		children["serverId"] = add("agent_mcp_servers", "agent_id, server_name, transport", agent, name+" server", "http")
		children["skillId"] = add("agent_skills", "agent_id, skill_name, skill_source", agent, name+" skill", "inline")
		children["envVarId"] = add("agent_environment_variables", "agent_id, key, encrypted_value", agent, "SEEDED", "value")
		children["sessionId"] = add("agent_chat_sessions", "agent_id, project_id, member_id, title", agent, projectID, memberID, name+" chat")
	}
	p["conversationId"] = add("agent_conversations", "agent_id, project_id, trigger_type, status",
		p["agentId"], projectID, "chat_message", "finished")
	add("agent_conversation_events", "conversation_id, event_index, event_type, event_source, payload",
		p["conversationId"], 0, "message", "agent", `{"text":"`+name+` reply"}`)

	folder := name + "-folder"
	exec(`INSERT INTO project_wiki_spaces (project_id, wiki_folder_id) VALUES ($1, $2)`, projectID, folder)
	p["wikiPageId"] = folder + "-page"
	return projectObjects{params: p, siblings: siblings, uploads: uploads, nodes: nodes}
}

type projectRoute struct {
	method, pattern string
}

// projectRoutes walks the running router, so a route added later is tested
// without touching this file.
func projectRoutes(t *testing.T, env *e2eEnv) []projectRoute {
	t.Helper()
	var routes []projectRoute
	err := chi.Walk(env.engine.(chi.Routes), func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(pattern, projectRoutePrefix) {
			routes = append(routes, projectRoute{method, pattern})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk routes: %v", err)
	}
	if len(routes) < 100 {
		t.Fatalf("expected every project route to be registered, got %d", len(routes))
	}
	return routes
}

func (r projectRoute) String() string {
	return r.method + " " + strings.TrimPrefix(r.pattern, "/api/v1")
}

// objectParam names the seeded value for a parameter. Two names mean different
// objects depending on the route.
func (r projectRoute) objectParam(param string) string {
	switch {
	case param == "transitionId" && !strings.Contains(r.pattern, "{workflowId}"):
		return "statusTransitionId"
	case param == "recordId" && !strings.Contains(r.pattern, "{taskId}"):
		return "wikiPageId"
	}
	return param
}

// params lists the parameters below the project.
func (r projectRoute) params() []string {
	var names []string
	for _, match := range pathParam.FindAllStringSubmatch(r.pattern, -1) {
		if match[1] != "projectId" {
			names = append(names, match[1])
		}
	}
	return names
}

func (r projectRoute) path(value func(param string) string) string {
	path := pathParam.ReplaceAllStringFunc(r.pattern, func(match string) string {
		return value(strings.Trim(match, "{}"))
	})
	if strings.HasSuffix(r.pattern, "/views") || strings.HasSuffix(r.pattern, "/views/") || strings.HasSuffix(r.pattern, "/views/positions") {
		path += "?sprint_id=" + value("sprintId")
	}
	if strings.HasSuffix(r.pattern, "/wiki-space/search") {
		path += "?q=page"
	}
	return path
}

func (r projectRoute) body() any {
	if r.method == http.MethodGet || r.method == http.MethodDelete {
		return nil
	}
	return map[string]any{"title": "renamed"}
}

// tableCounts is a fingerprint of everything stored, to show that a refused
// request changed nothing.
func tableCounts(t *testing.T, env *e2eEnv) map[string]string {
	t.Helper()
	var tables []string
	if err := env.db.SelectContext(env.ctx, &tables, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`); err != nil {
		t.Fatalf("list tables: %v", err)
	}
	prints := make(map[string]string, len(tables))
	for _, table := range tables {
		var print string
		query := fmt.Sprintf(`SELECT count(*) || ':' || coalesce(md5(string_agg(r::text, '|' ORDER BY r::text)), '') FROM %q r`, table)
		if err := env.db.GetContext(env.ctx, &print, query); err != nil {
			t.Fatalf("fingerprint %s: %v", table, err)
		}
		prints[table] = print
	}
	return prints
}

func requireSameAnswerAsMissing(t *testing.T, o ownerClient, method, named, missing string, namedBody, missingBody any) {
	t.Helper()
	wantStatus, wantBody := o.call(t, method, missing, missingBody)
	if wantStatus != http.StatusNotFound {
		t.Errorf("missing object: expected 404, got %d %s", wantStatus, wantBody)
	}
	gotStatus, gotBody := o.call(t, method, named, namedBody)
	if gotStatus != http.StatusNotFound || gotBody != wantBody {
		t.Errorf("object that does not belong: got %d %s\nmissing object gets %d %s", gotStatus, gotBody, wantStatus, wantBody)
	}
}

// callsWiki reports whether the route is served by the project's wiki space.
func (r projectRoute) callsWiki() bool {
	return strings.HasPrefix(r.pattern, projectRoutePrefix+"/wiki-space")
}

// requireWikiIdentityRefusal expects o, a caller without a Vortex identity, to
// be refused before the Wiki is asked anything.
func requireWikiIdentityRefusal(t *testing.T, o ownerClient, method, path string, body any) {
	t.Helper()
	before := o.env.wikiStub.requestCount()
	status, answer := o.call(t, method, path, body)
	if status != http.StatusForbidden || !strings.Contains(answer, "WIKI_IDENTITY_REQUIRED") {
		t.Errorf("caller without identity: expected 403 WIKI_IDENTITY_REQUIRED, got %d %s", status, answer)
	}
	if after := o.env.wikiStub.requestCount(); after != before {
		t.Errorf("caller without identity: %d requests reached the Wiki", after-before)
	}
}

func TestE2EProjectObjects_RoutesRefuseObjectsOfAnotherProject(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	mine := seedProjectObjects(t, alice, "alpha")
	theirs := seedProjectObjects(t, bob, "beta")
	before := tableCounts(t, env)
	callers := map[string]ownerClient{"owner": alice, "agent": agentOf(env, mine)}

	for _, route := range projectRoutes(t, env) {
		params := route.params()
		if strings.Contains(route.path(func(string) string { return "" }), "sprint_id=") {
			params = append(params, "sprintId")
		}
		for i, foreign := range params {
			if foreign == "taskNumber" {
				continue // a number only has meaning inside the project in the path
			}
			// Everything from the foreign object down belongs to the other
			// project: the most convincing request there is.
			fromHere := map[string]bool{}
			for _, param := range params[i:] {
				fromHere[param] = true
			}
			t.Run(route.String()+" foreign "+foreign, func(t *testing.T) {
				named := route.path(func(param string) string {
					if fromHere[param] {
						return theirs.params[route.objectParam(param)]
					}
					return mine.params[route.objectParam(param)]
				})
				missing := route.path(func(param string) string {
					if fromHere[param] {
						return uuid.NewString()
					}
					return mine.params[route.objectParam(param)]
				})
				for caller, o := range callers {
					t.Run(caller, func(t *testing.T) {
						if caller == "agent" && foreign == "recordId" && route.callsWiki() {
							requireWikiIdentityRefusal(t, o, route.method, named, route.body())
							requireWikiIdentityRefusal(t, o, route.method, missing, route.body())
							return
						}
						requireSameAnswerAsMissing(t, o, route.method, named, missing, route.body(), route.body())
					})
				}
			})
		}
		for _, child := range params {
			sibling, ok := mine.siblings[route.objectParam(child)]
			if !ok {
				continue
			}
			t.Run(route.String()+" sibling "+child, func(t *testing.T) {
				with := func(value string) string {
					return route.path(func(param string) string {
						if param == child {
							return value
						}
						return mine.params[route.objectParam(param)]
					})
				}
				for caller, o := range callers {
					t.Run(caller, func(t *testing.T) {
						requireSameAnswerAsMissing(t, o, route.method, with(sibling), with(uuid.NewString()), route.body(), route.body())
					})
				}
			})
		}
	}

	if after := tableCounts(t, env); fmt.Sprint(after) != fmt.Sprint(before) {
		for table, print := range after {
			if before[table] != print {
				t.Errorf("refused requests changed table %s", table)
			}
		}
	}
	if writes := env.wikiStub.pageWrites(); len(writes) > 0 {
		t.Errorf("refused requests reached the Wiki: %v", writes)
	}
}

// The other half: the same routes still serve the owner's own objects.
func TestE2EProjectObjects_RoutesServeOwnObjects(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	mine := seedProjectObjects(t, alice, "alpha")

	routes := projectRoutes(t, env)
	// Deepest deletes first, and sprints after the views they own, so that no
	// delete removes another one's object.
	order := func(r projectRoute) int {
		if r.method != http.MethodDelete {
			return 0
		}
		rank := 100 - 2*strings.Count(strings.TrimSuffix(r.pattern, "/"), "/")
		if strings.Contains(r.pattern, "{sprintId}") {
			rank++
		}
		return rank
	}
	sort.SliceStable(routes, func(i, j int) bool { return order(routes[i]) < order(routes[j]) })

	for _, route := range routes {
		if strings.Contains(route.pattern, "/attachments") && env.attachmentSvc == nil {
			continue
		}
		t.Run(route.String(), func(t *testing.T) {
			path := route.path(func(param string) string { return mine.params[route.objectParam(param)] })
			status, body := alice.call(t, route.method, path, route.body())
			switch {
			case status == http.StatusNotFound || status == http.StatusForbidden || status == http.StatusUnauthorized:
				t.Errorf("own object refused: %d %s", status, body)
			case (route.method == http.MethodGet || route.method == http.MethodDelete) && status >= 300 && status != http.StatusConflict:
				t.Errorf("expected success, got %d %s", status, body)
			}
		})
	}
	if writes := env.wikiStub.pageWrites(); len(writes) == 0 {
		t.Error("expected the owner's page delete to reach the Wiki")
	}
}

func TestE2EProjectObjects_BodiesRefuseObjectsOfAnotherProject(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	mine := seedProjectObjects(t, alice, "alpha")
	theirs := seedProjectObjects(t, bob, "beta")
	p, f := mine.params, theirs.params
	project := "/api/v1/projects/" + p["projectId"]
	before := tableCounts(t, env)
	callers := map[string]ownerClient{"owner": alice, "agent": agentOf(env, mine)}

	// %s is replaced by the other project's id, then by an id nobody has.
	cases := []struct {
		name, method, path, body, foreign string
	}{
		{"create task type", "POST", "/tasks", `{"title":"t","task_type_id":"%s"}`, f["typeId"]},
		{"create task status", "POST", "/tasks", `{"title":"t","status_id":"%s"}`, f["statusId"]},
		{"create task sprint", "POST", "/tasks", `{"title":"t","sprint_id":"%s"}`, f["sprintId"]},
		{"create task parent", "POST", "/tasks", `{"title":"t","parent_task_id":"%s"}`, f["taskId"]},
		{"create task version", "POST", "/tasks", `{"title":"t","version_id":"%s"}`, f["versionId"]},
		{"create task component", "POST", "/tasks", `{"title":"t","component_id":"%s"}`, f["componentId"]},
		{"create task assignee", "POST", "/tasks", `{"title":"t","assignee_ids":["%s"]}`, f["memberId"]},
		{"create task reporter", "POST", "/tasks", `{"title":"t","reporter_id":"%s"}`, f["memberId"]},
		{"update task sprint", "PATCH", "/tasks/" + p["taskId"], `{"sprint_id":"%s"}`, f["sprintId"]},
		{"update task status", "PATCH", "/tasks/" + p["taskId"], `{"status_id":"%s"}`, f["statusId"]},
		{"update task one of two assignees", "PATCH", "/tasks/" + p["taskId"], `{"assignee_ids":["` + p["memberId"] + `","%s"]}`, f["memberId"]},
		{"field name in capitals", "PATCH", "/tasks/" + p["taskId"], `{"SPRINT_ID":"%s"}`, f["sprintId"]},
		{"field given twice", "PATCH", "/tasks/" + p["taskId"], `{"sprint_id":"%s","sprint_id":"` + p["sprintId"] + `"}`, f["sprintId"]},
		{"link target", "POST", "/tasks/" + p["taskId"] + "/links", `{"target_task_id":"%s","link_type":"blocks"}`, f["taskId"]},
		{"upload of another project", "POST", "/tasks/" + p["taskId"] + "/attachments/complete-upload", `{"file_id":"%s"}`, theirs.uploads[0]},
		{"upload of another task", "POST", "/tasks/" + p["taskId"] + "/attachments/complete-upload", `{"file_id":"%s"}`, mine.uploads[1]},
		{"move tasks in view", "PUT", "/views/" + p["viewId"] + "/task-positions", `{"items":[{"task_id":"` + p["taskId"] + `","position":1},{"task_id":"%s","position":2}]}`, f["taskId"]},
		{"move list given twice", "PUT", "/views/" + p["viewId"] + "/task-positions", `{"items":[{"task_id":"%s"}],"items":[{"position":2}]}`, f["taskId"]},
		{"complete sprint into", "POST", "/sprints/" + p["sprintId"] + "/complete", `{"move_to_sprint_id":"%s"}`, f["sprintId"]},
		{"status transition from", "POST", "/status-transitions", `{"from_status_id":"%s","to_status_id":"` + p["statusId"] + `"}`, f["statusId"]},
		{"status transition to", "POST", "/status-transitions", `{"to_status_id":"%s"}`, f["statusId"]},
		{"status transition type", "POST", "/status-transitions", `{"task_type_id":"%s","to_status_id":"` + p["statusId"] + `"}`, f["typeId"]},
		{"custom field type", "POST", "/custom-fields", `{"field_key":"k","display_name":"K","field_type":"text","task_type_id":"%s"}`, f["typeId"]},
		{"component lead", "POST", "/components", `{"name":"c","lead_member_id":"%s"}`, f["memberId"]},
		{"workflow node", "POST", "/workflows/" + p["workflowId"] + "/nodes", `{"task_id":"%s"}`, f["taskId"]},
		{"workflow rule status", "POST", "/workflows/" + p["workflowId"] + "/status-rules", `{"status_id":"%s","assignee_member_id":"` + p["memberId"] + `"}`, f["statusId"]},
		{"workflow rule member", "POST", "/workflows/" + p["workflowId"] + "/status-rules", `{"status_id":"` + p["statusId"] + `","assignee_member_id":"%s"}`, f["memberId"]},
		{"workflow transition", "POST", "/workflows/" + p["workflowId"] + "/status-transitions", `{"status_id":"` + p["statusId"] + `","next_status_id":"%s"}`, f["statusId"]},
		{"workflow edge", "POST", "/workflows/" + p["workflowId"] + "/edges", `{"source_node_id":"` + mine.nodes[0] + `","target_node_id":"%s"}`, theirs.nodes[1]},
		{"workflow edge to sibling workflow", "POST", "/workflows/" + p["workflowId"] + "/edges", `{"source_node_id":"` + mine.nodes[1] + `","target_node_id":"%s"}`, mine.siblings["nodeId"]},
		{"member role", "PATCH", "/members/" + p["memberId"], `{"project_role_id":"%s"}`, f["roleId"]},
		{"agent role", "POST", "/agents", `{"name":"n","handle":"h","llm_provider":"p","llm_model":"m","llm_api_key":"k","llm_base_url":"u","project_role_id":"%s"}`, f["roleId"]},
		{"copy configuration", "POST", "/copy-config", `{"source_project_id":"%s"}`, f["projectId"]},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := project + c.path
			for caller, o := range callers {
				t.Run(caller, func(t *testing.T) {
					requireSameAnswerAsMissing(t, o, c.method, path, path,
						fmt.Sprintf(c.body, c.foreign), fmt.Sprintf(c.body, uuid.NewString()))
				})
			}
		})
	}
	if after := tableCounts(t, env); fmt.Sprint(after) != fmt.Sprint(before) {
		for table, print := range after {
			if before[table] != print {
				t.Errorf("refused requests changed table %s", table)
			}
		}
	}

	t.Run("own references are accepted", func(t *testing.T) {
		status, body := alice.call(t, http.MethodPost, project+"/tasks", map[string]any{
			"title": "complete", "task_type_id": p["typeId"], "status_id": p["statusId"], "sprint_id": p["sprintId"],
			"parent_task_id": p["taskId"], "version_id": p["versionId"], "component_id": p["componentId"],
			"assignee_ids": []string{p["memberId"]}, "reporter_id": p["memberId"],
		})
		if status != http.StatusCreated {
			t.Errorf("expected 201, got %d %s", status, body)
		}
		status, body = alice.call(t, http.MethodPatch, project+"/tasks/"+p["taskId"], `{"sprint_id":null,"assignee_ids":[]}`)
		if status != http.StatusOK {
			t.Errorf("clearing references: expected 200, got %d %s", status, body)
		}
	})
}

func TestE2EProjectObjects_CopyConfigurationNeedsReadOnSource(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	target := createProjectViaAPI(t, env, alice.client, alice.token, "target", "")
	own := createProjectViaAPI(t, env, alice.client, alice.token, "own source", "")
	theirs := createProjectViaAPI(t, env, bob.client, bob.token, "their source", "")
	for project, name := range map[string]string{own: "from own", theirs: "from theirs"} {
		if _, err := env.db.ExecContext(env.ctx, `INSERT INTO task_types (project_id, name) VALUES ($1, $2)`, project, name); err != nil {
			t.Fatalf("seed type: %v", err)
		}
	}
	copyFrom := func(source string) (int, string) {
		return alice.call(t, http.MethodPost, "/api/v1/projects/"+target+"/copy-config", map[string]any{"source_project_id": source})
	}
	targetTypes := func() string {
		_, body := alice.call(t, http.MethodGet, "/api/v1/projects/"+target+"/task-types", nil)
		return body
	}

	_, missing := copyFrom(uuid.NewString())
	if status, body := copyFrom(theirs); status != http.StatusNotFound || body != missing {
		t.Errorf("source the caller cannot read: got %d %s, missing project gets %s", status, body, missing)
	}
	if strings.Contains(targetTypes(), "from theirs") {
		t.Error("a refused copy still copied")
	}
	if status, body := copyFrom(own); status != http.StatusOK {
		t.Errorf("own source: expected 200, got %d %s", status, body)
	}
	if !strings.Contains(targetTypes(), "from own") {
		t.Error("expected the own source's type to be copied")
	}

	// Reading the source is enough: bob lets alice in with a read-only role.
	role := createProjectRoleWithReadOnly(t, env, theirs)
	user, err := env.userRepo.FindByUsername(env.ctx, "alice")
	if err != nil {
		t.Fatalf("find alice: %v", err)
	}
	addMemberViaAPI(t, env, bob.client, bob.token, theirs, user.ID.String(), role)
	if status, body := copyFrom(theirs); status != http.StatusOK {
		t.Errorf("source the caller may read: expected 200, got %d %s", status, body)
	}
	if !strings.Contains(targetTypes(), "from theirs") {
		t.Error("expected the shared source's type to be copied")
	}
}

func createProjectRoleWithReadOnly(t *testing.T, env *e2eEnv, projectID string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := env.db.ExecContext(env.ctx, `INSERT INTO project_roles (id, project_id, role_name, permissions)
		VALUES ($1, $2, 'reader', '{"projects.read": true, "tasks.read": true}')`, id, projectID); err != nil {
		t.Fatalf("create reader role: %v", err)
	}
	return id
}

// A public project is readable by anyone, but only its own objects are.
func TestE2EProjectObjects_PublicProjectOpensOnlyItsOwnObjects(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	public := seedProjectObjects(t, alice, "alpha")
	private := seedProjectObjects(t, bob, "beta")
	if _, err := env.db.ExecContext(env.ctx, `UPDATE projects SET is_public = true WHERE id = $1`, public.params["projectId"]); err != nil {
		t.Fatalf("publish project: %v", err)
	}
	anonymous := anonymousCaller(env)
	own := func(route projectRoute) func(string) string {
		return func(param string) string { return public.params[route.objectParam(param)] }
	}
	open := map[string]bool{}
	for _, route := range projectRoutes(t, env) {
		if strings.Contains(route.pattern, "/attachments") && env.attachmentSvc == nil {
			continue
		}
		if route.method == http.MethodGet && route.callsWiki() {
			// Open by permission, but there is nobody to ask the Wiki as.
			requireWikiIdentityRefusal(t, anonymous, route.method, route.path(own(route)), route.body())
			continue
		}
		status, body := anonymous.call(t, route.method, route.path(own(route)), route.body())
		if status == http.StatusUnauthorized {
			continue // not open to the public
		}
		if route.method != http.MethodGet || status != http.StatusOK {
			t.Errorf("%s: a visitor got %d %s", route, status, body)
			continue
		}
		open[strings.TrimPrefix(strings.TrimSuffix(route.pattern, "/"), projectRoutePrefix)] = true
		for i, foreign := range route.params() {
			if foreign == "taskNumber" {
				continue
			}
			t.Run(route.String()+" foreign "+foreign, func(t *testing.T) {
				with := func(value func(param string) string) string {
					return route.path(func(param string) string {
						if slices.Contains(route.params()[i:], param) {
							return value(param)
						}
						return own(route)(param)
					})
				}
				requireSameAnswerAsMissing(t, anonymous, route.method,
					with(func(param string) string { return private.params[route.objectParam(param)] }),
					with(func(string) string { return uuid.NewString() }), nil, nil)
			})
		}
	}
	for _, suffix := range []string{"", "/activities", "/links", "/worklogs", "/wiki-links"} {
		if !open["/tasks/{taskId}"+suffix] {
			t.Errorf("expected a visitor to read /tasks/{taskId}%s of a public project", suffix)
		}
	}
}

// Without access to the project the answer stays "forbidden", whether or not
// the object named exists.
func TestE2EProjectObjects_PermissionIsCheckedFirst(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	mine := seedProjectObjects(t, alice, "alpha")
	base := "/api/v1/projects/" + mine.params["projectId"] + "/tasks/"
	for _, task := range []string{mine.params["taskId"], uuid.NewString()} {
		if status, body := bob.call(t, http.MethodGet, base+task+"/activities", nil); status != http.StatusForbidden {
			t.Errorf("expected 403, got %d %s", status, body)
		}
	}
}

// An agent is refused other projects' objects, not its own project's.
func TestE2EProjectObjects_AgentIsServedItsOwnProject(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	mine := seedProjectObjects(t, alice, "alpha")
	theirs := seedProjectObjects(t, bob, "beta")
	agent := agentOf(env, mine)
	project := "/api/v1/projects/" + mine.params["projectId"]

	for _, route := range projectRoutes(t, env) {
		if route.method != http.MethodGet || !strings.Contains(route.pattern, "{taskId}") ||
			(strings.Contains(route.pattern, "/attachments") && env.attachmentSvc == nil) {
			continue
		}
		path := route.path(func(param string) string { return mine.params[route.objectParam(param)] })
		if status, body := agent.call(t, route.method, path, nil); status != http.StatusOK {
			t.Errorf("%s: expected 200, got %d %s", route, status, body)
		}
	}
	if status, body := agent.call(t, http.MethodPatch, project+"/tasks/"+mine.params["taskId"],
		map[string]any{"sprint_id": mine.params["sprintId"]}); status != http.StatusOK {
		t.Errorf("own task and sprint: expected 200, got %d %s", status, body)
	}
	if status, body := agent.call(t, http.MethodGet,
		"/api/v1/projects/"+theirs.params["projectId"]+"/tasks/"+theirs.params["taskId"], nil); status != http.StatusForbidden {
		t.Errorf("project the agent is not in: expected 403, got %d %s", status, body)
	}

	// Copying configuration asks what the agent may read, not what the person
	// behind the agent key may.
	copyFromTheirs := func() (int, string) {
		return agent.call(t, http.MethodPost, project+"/copy-config", map[string]any{"source_project_id": theirs.params["projectId"]})
	}
	if status, body := copyFromTheirs(); status != http.StatusNotFound {
		t.Errorf("source the agent cannot read: expected 404, got %d %s", status, body)
	}
	role := createProjectRoleWithReadOnly(t, env, theirs.params["projectId"])
	if _, err := env.db.ExecContext(env.ctx, `INSERT INTO project_members (project_id, agent_id, member_type, project_role_id)
		VALUES ($1, $2, 'agent', $3)`, theirs.params["projectId"], agent.agentID, role); err != nil {
		t.Fatalf("let the agent read the source: %v", err)
	}
	if status, body := copyFromTheirs(); status != http.StatusOK {
		t.Errorf("source the agent may read: expected 200, got %d %s", status, body)
	}
}
