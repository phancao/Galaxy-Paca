package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"

	userdom "github.com/Paca-AI/api/internal/domain/user"
)

// SPA-19043: a plugin reads and announces only what belongs to the project of
// the running call, and there only what the caller may do.

const (
	probePlugin = "com.paca.scope-probe"
	probeSchema = "plugin_data_com_paca_scope_probe"
)

// Answers of a step, as probeApp.answers reports them.
const (
	given   = "given"
	refused = "refused"
)

type probeApp struct {
	*pluginApp
	redis *redis.Client
}

// answers returns what the plugin got under entry ("init", "request", "event")
// by step key, and forgets it.
func (a *probeApp) answers(entry string) map[string]string {
	a.t.Helper()
	out := map[string]string{}
	for _, row := range a.strings1(`DELETE FROM `+probeSchema+`.plugin_kv WHERE starts_with(key, $1) RETURNING key || '=' || value`, entry+"/") {
		key, value, _ := strings.Cut(strings.TrimPrefix(row, entry+"/"), "=")
		switch value {
		case "0", `{"error":"not found"}`:
			out[key] = refused
		default:
			out[key] = given
			if strings.Contains(value, `"error"`) {
				out[key] = value
			}
		}
	}
	return out
}

func expectAnswers(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for key, answer := range want {
		if got[key] != answer {
			t.Errorf("%s: %s is %q, want %q", what, key, got[key], answer)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%s: %d answers, want %d: %v", what, len(got), len(want), got)
	}
}

// event records an event the way the application does and waits until the plugin
// has handled it.
func (a *probeApp) event(payload map[string]any) map[string]string {
	a.t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.redis.XAdd(context.Background(), &redis.XAddArgs{
		Stream: "paca.plugin_events", Values: map[string]any{"type": "task.updated", "payload": string(body)},
	}).Err(); err != nil {
		a.t.Fatal(err)
	}
	const last = "event/record core name"
	for range 200 {
		if len(a.strings1(`SELECT key FROM `+probeSchema+`.plugin_kv WHERE key = $1`, last)) == 1 {
			return a.answers("event")
		}
		time.Sleep(100 * time.Millisecond)
	}
	a.t.Fatal("the plugin did not handle the event")
	return nil
}

// project makes a project with one task and a role for its members.
func (a *probeApp) project(name, permissions string) (projectID, taskID, roleID string) {
	a.t.Helper()
	projectID = a.strings1(`INSERT INTO projects (name, task_id_prefix) VALUES ($1, 'P') RETURNING id::text`, name)[0]
	taskID = a.strings1(`INSERT INTO tasks (project_id, task_number, title) VALUES ($1, 1, $2) RETURNING id::text`, projectID, "task of "+name)[0]
	return projectID, taskID, a.role(projectID, permissions)
}

func (a *probeApp) role(projectID, permissions string) string {
	a.t.Helper()
	return a.strings1(`INSERT INTO project_roles (project_id, role_name, permissions) VALUES ($1, gen_random_uuid()::text, $2) RETURNING id::text`, projectID, permissions)[0]
}

func (a *probeApp) join(username, projectID, roleID string) {
	a.t.Helper()
	a.strings1(`INSERT INTO project_members (project_id, user_id, project_role_id)
		SELECT $1, id, $2 FROM users WHERE username = $3 RETURNING id::text`, projectID, roleID, username)
}

func TestE2E_PluginStaysInTheProjectOfTheCall(t *testing.T) {
	plain := startPluginApp(t, map[string]string{
		"DB_APP_ROLE": scopeAppRole, "AGENT_API_KEY": e2eAgentKey, "AGENT_HEADER_IMPERSONATION": "enabled",
	}, nil)
	options, err := redis.ParseURL(strings.TrimSuffix(sharedRedisURL, "/0") + "/10")
	if err != nil {
		t.Fatal(err)
	}
	app := &probeApp{pluginApp: plain, redis: redis.NewClient(options)}
	t.Cleanup(func() { _ = app.redis.Close() })
	published := app.redis.Subscribe(t.Context(), "paca.events")
	t.Cleanup(func() { _ = published.Close() })
	if _, err := published.Receive(t.Context()); err != nil {
		t.Fatal(err)
	}

	const full = `{"projects.read":true,"tasks.read":true,"tasks.write":true,"project.members.read":true}`
	projectA, taskA, fullRole := app.project("A", full)
	projectB, taskB, _ := app.project("B", full)
	projectGone, _, _ := app.project("Gone", full)
	member, limited := app.member("probe-member"), app.member("probe-limited")
	app.join("probe-member", projectA, fullRole)
	app.join("probe-limited", projectA, app.role(projectA, `{"projects.read":true,"tasks.read":true}`))

	forged := fmt.Sprintf(`{"project_id":%q,"recipient_user_id":"11111111-1111-4111-8111-111111111111","text":"hi"}`, projectB)
	record := func(task, activity string) []string {
		return []string{fmt.Sprintf(`{"task_id":%q,"activity_type":%q,"content":{"text":"hi"}}`, task, activity)}
	}
	wasm := probeModule([]probeStep{
		{"tasks A", "tasks_list", []string{projectA}}, {"tasks B", "tasks_list", []string{projectB}},
		{"task A", "task_get", []string{taskA}}, {"task B", "task_get", []string{taskB}},
		{"project A", "project_get", []string{projectA}}, {"project B", "project_get", []string{projectB}},
		{"members A", "members_list", []string{projectA}}, {"members B", "members_list", []string{projectB}},
		{"emit", "event_emit", []string{"note.added", forged}},
		{"emit task name", "event_emit", []string{"task.updated", forged}},
		{"emit workflow name", "event_emit", []string{"workflow.updated", forged}},
		{"emit notification name", "event_emit", []string{"notification.created", forged}},
		{"emit another plugin's name", "event_emit", []string{"plugin.com.paca.other.note", forged}},
		{"record A", "activity_record", record(taskA, "note.added")}, {"record B", "activity_record", record(taskB, "note.added")},
		{"record core name", "activity_record", record(taskA, "task.updated")},
	})
	// Everything refused; the cases below change what is given.
	nothing := map[string]string{}
	for _, key := range []string{
		"tasks A", "tasks B", "task A", "task B", "project A", "project B", "members A", "members B",
		"emit", "emit task name", "emit workflow name", "emit notification name", "emit another plugin's name",
		"record A", "record B", "record core name",
	} {
		nothing[key] = refused
	}
	with := func(keys ...string) map[string]string {
		want := maps.Clone(nothing)
		for _, key := range keys {
			want[key] = given
		}
		return want
	}
	allOfA := with("tasks A", "task A", "project A", "members A", "emit", "record A")

	inProject := map[string]any{"method": http.MethodGet, "path": "/projects/:projectId/run", "middlewares": []map[string]any{
		{"name": "authn"}, {"name": "requirePermissions", "scope": "project", "permissions": []string{"projects.read"}},
	}}
	manifest := map[string]any{
		"id": probePlugin, "displayName": "probe", "version": "1.0.0", "backend": map[string]any{
			"wasm": "backend.wasm", "eventSubscriptions": []string{"task.updated"},
			"routes": []map[string]any{inProject, authnRoute(http.MethodGet, "/open/:projectId/run"), publicRoute(http.MethodGet, "/public")},
		},
	}
	placeBackend(t, app.wasmDir, probePlugin, manifest, wasm)
	status, body := app.call(http.MethodPost, "/admin/plugins", map[string]any{
		"name": probePlugin, "version": "1.0.0", "enabled": true, "manifest": manifest, "files_sha256": app.hashes(probePlugin),
	})
	if status != http.StatusCreated {
		t.Fatalf("install: %d %s", status, body)
	}
	request := func(token, path string, want int) map[string]string {
		t.Helper()
		if status, body := app.callAs(token, http.MethodGet, "/plugins/"+probePlugin+path, nil); status != want {
			t.Errorf("%s: %d %s", path, status, body)
		}
		return app.answers("request")
	}

	t.Run("nothing while it starts", func(t *testing.T) {
		expectAnswers(t, "Init", app.answers("init"), nothing)
	})
	t.Run("the caller's permissions in the request's project", func(t *testing.T) {
		expectAnswers(t, "member of A", request(member, "/projects/"+projectA+"/run", http.StatusOK), allOfA)
		expectAnswers(t, "member of A who may not see members or write",
			request(limited, "/projects/"+projectA+"/run", http.StatusOK), with("tasks A", "task A", "project A", "emit"))
		if got := request(member, "/projects/"+projectB+"/run", http.StatusForbidden); len(got) != 0 {
			t.Errorf("the plugin ran for a project the caller is not in: %v", got)
		}
	})
	t.Run("nothing without a project or a caller", func(t *testing.T) {
		expectAnswers(t, "route without a project permission", request(member, "/open/"+projectA+"/run", http.StatusOK), nothing)
		expectAnswers(t, "nobody signed in", request("", "/public", http.StatusOK), nothing)
	})
	t.Run("the event's project while it handles an event", func(t *testing.T) {
		expectAnswers(t, "event of A", app.event(map[string]any{"project_id": projectA, "task_id": taskA}), allOfA)
		expectAnswers(t, "event without a project", app.event(map[string]any{"task_id": taskA}), nothing)
		app.strings1(`UPDATE projects SET deleted_at = now() WHERE id = $1 RETURNING id::text`, projectGone)
		expectAnswers(t, "event of a deleted project", app.event(map[string]any{"project_id": projectGone}), nothing)
	})
	t.Run("a permission lost while an event waits", func(t *testing.T) {
		app.strings1(`UPDATE project_roles SET permissions = '{"projects.read":true}' WHERE id = $1 RETURNING id::text`, fullRole)
		expectAnswers(t, "the person's own request", request(member, "/projects/"+projectA+"/run", http.StatusOK), with("project A", "emit"))
		actor := app.strings1(`SELECT id::text FROM users WHERE username = 'probe-member'`)[0]
		expectAnswers(t, "the event they caused", app.event(map[string]any{"project_id": projectA, "actor_id": actor}), allOfA)
	})

	t.Run("what is announced and recorded", func(t *testing.T) {
		const typ = "plugin." + probePlugin + ".note.added"
		// Recorded: one request and two events in A, the events without an author.
		var rows []string
		for range 100 {
			rows = app.strings1(`SELECT activity_type || ' ' || (actor_id IS NOT NULL) FROM task_activities ORDER BY created_at`)
			if len(rows) >= 3 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if want := []string{typ + " true", typ + " false", typ + " false"}; fmt.Sprint(rows) != fmt.Sprint(want) {
			t.Errorf("recorded %v, want %v", rows, want)
		}
		announced := 0
		for {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			message, err := published.ReceiveMessage(ctx)
			cancel()
			if err != nil {
				break
			}
			var event struct {
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal([]byte(message.Payload), &event); err != nil {
				t.Fatal(err)
			}
			if event.Type != typ || event.Payload["project_id"] != projectA || event.Payload["recipient_user_id"] != nil {
				t.Errorf("announced %s", message.Payload)
			}
			if event.Payload["text"] == "hi" {
				announced++
			}
		}
		if announced != 5 {
			t.Errorf("%d events announced, want 5", announced)
		}
	})

	// The account agents sign in with may do everything in both projects here,
	// the agent itself little and only in A.
	t.Run("an agent's own permissions, not its account's", func(t *testing.T) {
		for _, project := range []string{projectA, projectB} {
			app.strings1(`INSERT INTO project_members (project_id, user_id, project_role_id) VALUES ($1, $2, $3) RETURNING id::text`,
				project, userdom.SystemActorUserID.String(), app.role(project, full))
		}
		agent := app.strings1(`INSERT INTO agents (project_id, name, handle, llm_provider, llm_model, llm_api_key_secret, llm_base_url)
			VALUES ($1, 'probe', 'probe', 'provider', 'model', 'secret', 'http://llm.invalid') RETURNING id::text`, projectA)[0]
		app.strings1(`INSERT INTO project_members (project_id, agent_id, member_type, project_role_id) VALUES ($1, $2, 'agent', $3) RETURNING id::text`,
			projectA, agent, app.role(projectA, `{"projects.read":true,"tasks.read":true}`))

		asAgent := func(agentID, project string, want int) map[string]string {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, app.base+"/api/v1/plugins/"+probePlugin+"/projects/"+project+"/run", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-API-Key", e2eAgentKey)
			if agentID != "" {
				req.Header.Set("X-Agent-ID", agentID)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("agent %q in %s: %d, want %d", agentID, project, resp.StatusCode, want)
			}
			return app.answers("request")
		}
		expectAnswers(t, "the account", asAgent("", projectA, http.StatusOK), allOfA)
		expectAnswers(t, "the agent", asAgent(agent, projectA, http.StatusOK), with("tasks A", "task A", "project A", "emit"))
		if got := asAgent(agent, projectB, http.StatusForbidden); len(got) != 0 {
			t.Errorf("the plugin ran for a project the agent is not in: %v", got)
		}
	})
}

// A platform token may name the person it acts for (act_as). The plugin then
// gets what that person may do, whatever the token's own account may.
func TestE2E_PluginGetsThePermissionsOfThePersonActedFor(t *testing.T) {
	const audience = "https://portal.example.test/paca-mcp"
	issuer, sign := e2eJWKSIssuer(t)
	app := &probeApp{pluginApp: preparePluginApp(t, map[string]string{
		"DB_APP_ROLE": scopeAppRole, "OIDC_TENANT": "scope",
		"GALAXY_TRUSTED_ISSUER": issuer, "GALAXY_BEARER_AUDIENCE": audience,
	})}
	const full = `{"projects.read":true,"tasks.read":true,"tasks.write":true,"project.members.read":true}`
	projectA, taskA, fullA := app.project("A", full)
	projectB, _, fullB := app.project("B", full)
	manifest := map[string]any{
		"id": probePlugin, "displayName": "probe", "version": "1.0.0", "backend": map[string]any{
			"wasm": "backend.wasm", "routes": []map[string]any{{"method": http.MethodGet, "path": "/projects/:projectId/run", "middlewares": []map[string]any{
				{"name": "authn"}, {"name": "requirePermissions", "scope": "project", "permissions": []string{"projects.read"}},
			}}},
		},
	}
	placeBackend(t, app.wasmDir, probePlugin, manifest, probeModule([]probeStep{
		{"tasks A", "tasks_list", []string{projectA}}, {"tasks B", "tasks_list", []string{projectB}},
		{"members A", "members_list", []string{projectA}},
		{"record A", "activity_record", []string{fmt.Sprintf(`{"task_id":%q,"activity_type":"note.added","content":{}}`, taskA)}},
	}))
	app.register(probePlugin, manifest, app.hashes(probePlugin))
	app.start()
	app.answers("init")

	for _, name := range []string{"acting-account", "acted-for"} {
		app.member(name)
		app.strings1(`UPDATE users SET oidc_sub = $1 WHERE username = $1 RETURNING id::text`, name)
	}
	app.join("acting-account", projectA, fullA)
	app.join("acting-account", projectB, fullB)
	app.join("acted-for", projectA, app.role(projectA, `{"projects.read":true,"tasks.read":true}`))

	run := func(actAs any, project string, want int) map[string]string {
		t.Helper()
		claims := jwt.MapClaims{"sub": "acting-account", "aud": audience, "tenant": "scope", "act_as_agent": "probe"}
		if actAs != nil {
			claims["act_as"] = actAs
		}
		if status, body := app.callAs(sign(claims), http.MethodGet, "/plugins/"+probePlugin+"/projects/"+project+"/run", nil); status != want {
			t.Errorf("act_as %v in %s: %d %s, want %d", actAs, project, status, body, want)
		}
		return app.answers("request")
	}
	expectAnswers(t, "the account itself", run(nil, projectA, http.StatusOK),
		map[string]string{"tasks A": given, "tasks B": refused, "members A": given, "record A": given})
	for _, actAs := range []any{"acted-for", map[string]any{"sub": "acted-for"}} {
		expectAnswers(t, fmt.Sprintf("act_as %v", actAs), run(actAs, projectA, http.StatusOK),
			map[string]string{"tasks A": given, "tasks B": refused, "members A": refused, "record A": refused})
		if got := run(actAs, projectB, http.StatusForbidden); len(got) != 0 {
			t.Errorf("the plugin ran for a project the person is not in: %v", got)
		}
	}
}
