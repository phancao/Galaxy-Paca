package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	globalroledom "github.com/Paca-AI/api/internal/domain/globalrole"
	"github.com/Paca-AI/api/internal/events"
)

// A chat session with an agent belongs to the member who started it (ADR-039
// A2): nobody else can write to it, read it, steer it or see it in a list.

// seedTeammate adds a second person to the project with the owner's role, so
// that only the ownership of a chat can tell the two apart.
func seedTeammate(t *testing.T, env *e2eEnv, project projectObjects, username string) ownerClient {
	t.Helper()
	teammate := seedProjectOwner(t, env, username)
	if _, err := env.db.ExecContext(env.ctx, `INSERT INTO project_members (project_id, user_id, project_role_id)
		SELECT owner.project_id, u.id, owner.project_role_id
		FROM agent_chat_sessions s JOIN project_members owner ON owner.id = s.member_id, users u
		WHERE s.id = $1 AND u.username = $2`, project.params["sessionId"], username); err != nil {
		t.Fatalf("add %s to the project: %v", username, err)
	}
	return teammate
}

// seedAdministrator is a person who may do everything in every project without
// being a member of any.
func seedAdministrator(t *testing.T, env *e2eEnv, username string) ownerClient {
	t.Helper()
	const password = "adminpass1!"
	seedUser(t, env, username, password, username)
	roleName := "ADMINISTRATOR_" + uuid.NewString()
	if err := env.roleRepo.Create(env.ctx, &globalroledom.GlobalRole{
		ID: uuid.New(), Name: roleName, Permissions: map[string]any{"*": true},
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	assignGlobalRolesByName(t, env, username, roleName)
	client, token := projectAdminLogin(t, env, username, password)
	return ownerClient{env: env, client: client, token: token}
}

// agentTriggers counts what was ever handed to the agent service.
func agentTriggers(t *testing.T, env *e2eEnv) int64 {
	t.Helper()
	n, err := env.redisClient.XLen(env.ctx, events.StreamAgentTriggers).Result()
	if err != nil {
		t.Fatalf("read agent triggers: %v", err)
	}
	return n
}

// listedConversations returns the ids and the total of the project's list.
func listedConversations(t *testing.T, o ownerClient, projectID string) ([]string, int) {
	t.Helper()
	status, body := o.call(t, http.MethodGet, "/api/v1/projects/"+projectID+"/conversations", nil)
	if status != http.StatusOK {
		t.Fatalf("list conversations: %d %s", status, body)
	}
	var answer struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("decode conversations: %v", err)
	}
	ids := make([]string, 0, len(answer.Data.Items))
	for _, item := range answer.Data.Items {
		ids = append(ids, item.ID)
	}
	return ids, answer.Data.Total
}

func TestE2EChatSessions_BelongToTheMemberWhoStartedThem(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	mine := seedProjectObjects(t, alice, "alpha")
	projectID, chat := mine.params["projectId"], mine.params["conversationId"]
	others := map[string]ownerClient{
		"teammate":      seedTeammate(t, env, mine, "bob"),
		"administrator": seedAdministrator(t, env, "root"),
		"agent":         agentOf(env, mine),
	}
	// Paused is the state in which a message or a stop would write and publish.
	if _, err := env.db.ExecContext(env.ctx, `UPDATE agent_conversations SET status = 'paused' WHERE id = $1`, chat); err != nil {
		t.Fatalf("pause the chat: %v", err)
	}
	taskWork := uuid.NewString()
	if _, err := env.db.ExecContext(env.ctx, `INSERT INTO agent_conversations (id, agent_id, project_id, trigger_type, task_id, status)
		VALUES ($1, $2, $3, 'task_assigned', $4, 'finished')`, taskWork, mine.params["agentId"], projectID, mine.params["taskId"]); err != nil {
		t.Fatalf("seed work on a task: %v", err)
	}
	// A chat that lost its session has no owner: it is listed for nobody.
	if _, err := env.db.ExecContext(env.ctx, `INSERT INTO agent_conversations (agent_id, project_id, trigger_type, status)
		VALUES ($1, $2, 'chat_message', 'finished')`, mine.params["agentId"], projectID); err != nil {
		t.Fatalf("seed a chat without a session: %v", err)
	}

	stored, triggers := tableCounts(t, env), agentTriggers(t, env)
	checked := 0
	for _, route := range projectRoutes(t, env) {
		var owned string
		for _, param := range route.params() {
			if param == "sessionId" || param == "conversationId" {
				owned = param
			}
		}
		if owned == "" {
			continue
		}
		checked++
		with := func(value string) string {
			return route.path(func(param string) string {
				if param == owned {
					return value
				}
				return mine.params[route.objectParam(param)]
			})
		}
		bodies := map[string]any{"message": map[string]any{"message": "hello"}, "nothing": map[string]any{}, "broken": "{"}
		if route.method == http.MethodGet {
			bodies = map[string]any{"nothing": nil}
		}
		for caller, o := range others {
			for name, body := range bodies {
				t.Run(route.String()+" "+caller+" sends "+name, func(t *testing.T) {
					requireSameAnswerAsMissing(t, o, route.method, with(mine.params[owned]), with(uuid.NewString()), body, body)
				})
			}
		}
	}
	if checked < 7 {
		t.Errorf("expected every chat and conversation route, checked %d", checked)
	}
	if after := tableCounts(t, env); fmt.Sprint(after) != fmt.Sprint(stored) {
		for table, print := range after {
			if stored[table] != print {
				t.Errorf("refused requests changed table %s", table)
			}
		}
	}
	if after := agentTriggers(t, env); after != triggers {
		t.Errorf("refused requests woke the agent %d time(s)", after-triggers)
	}

	for caller, o := range others {
		t.Run(caller+" sees work on tasks only", func(t *testing.T) {
			if ids, total := listedConversations(t, o, projectID); total != 1 || len(ids) != 1 || ids[0] != taskWork {
				t.Errorf("listed %v, total %d, want only %s", ids, total, taskWork)
			}
			if status, body := o.call(t, http.MethodGet, "/api/v1/projects/"+projectID+"/conversations/"+taskWork, nil); status != http.StatusOK {
				t.Errorf("work on a task: %d %s", status, body)
			}
		})
	}

	t.Run("the owner", func(t *testing.T) {
		if ids, total := listedConversations(t, alice, projectID); total != 2 || !strings.Contains(strings.Join(ids, " "), chat) {
			t.Errorf("listed %v, total %d, want the chat %s and %s", ids, total, chat, taskWork)
		}
		conversation := "/api/v1/projects/" + projectID + "/conversations/" + chat
		send := "/api/v1/projects/" + projectID + "/agents/" + mine.params["agentId"] + "/chat-sessions/" + mine.params["sessionId"] + "/messages"
		for _, step := range []struct {
			method, path string
			want         int
		}{
			{http.MethodGet, conversation, http.StatusOK},
			{http.MethodGet, conversation + "/events", http.StatusOK},
			{http.MethodPost, conversation + "/heartbeat", http.StatusOK},
			{http.MethodPost, send, http.StatusCreated},
			{http.MethodPost, conversation + "/messages", http.StatusOK},
			{http.MethodPost, conversation + "/pause", http.StatusOK},
			{http.MethodPost, conversation + "/stop", http.StatusOK},
		} {
			var body any
			if step.method == http.MethodPost {
				body = map[string]any{"message": "hello"}
			}
			if status, answer := alice.call(t, step.method, step.path, body); status != step.want {
				t.Errorf("%s %s: expected %d, got %d %s", step.method, step.path, step.want, status, answer)
			}
		}
		if after := agentTriggers(t, env); after != triggers+5 {
			t.Errorf("the owner's requests reached the agent %d time(s), want 5", after-triggers)
		}
	})

	// Leaving the project ends the access to the chats held there.
	t.Run("the owner after leaving", func(t *testing.T) {
		if _, err := env.db.ExecContext(env.ctx, `UPDATE project_members SET deleted_at = now()
			WHERE id = (SELECT member_id FROM agent_chat_sessions WHERE id = $1)`, mine.params["sessionId"]); err != nil {
			t.Fatalf("remove the owner: %v", err)
		}
		if status, body := alice.call(t, http.MethodGet, "/api/v1/projects/"+projectID+"/conversations/"+chat, nil); status == http.StatusOK {
			t.Errorf("a former member still reads the chat: %s", body)
		}
	})
}
