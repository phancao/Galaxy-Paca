# Project object checks

Generated from the router by `TestProjectObjectsDoc`; do not edit by hand.
Regenerate with `UPDATE_DOCS=1 go test ./internal/transport/http/router -run TestProjectObjectsDoc`.

Rules (ADR-039 A2), applied in one place, `middleware/project_objects.go`, to
every route under `/api/v1/projects/{projectId}`:

1. Every object named in the path, the query or the JSON body must belong to the
   project in the path.
2. A child object must belong to exactly the parent in the path.
3. An object that does not is answered like one that does not exist.
4. The permission check runs first, so a caller without access to the project
   gets the usual 403.
5. Copying configuration needs read permission on the source project, which
   must be in the same workspace.
6. A chat session with an agent, and every conversation in it, belongs to the
   member who started it. For anyone else, administrators and agents included,
   it does not exist, and lists leave it out.

A route with a parameter nobody wrote a rule for stops the service at startup.

## Fields checked in the body of every write

| Field | Must be |
|---|---|
| `assignee_ids` | member of the project, current or removed |
| `assignee_member_id` | member of the project, current or removed |
| `component_id` | component of the project |
| `file_id` | upload started on the task |
| `from_status_id` | task status of the project |
| `lead_member_id` | member of the project, current or removed |
| `move_to_sprint_id` | sprint of the project |
| `next_status_id` | task status of the project |
| `parent_task_id` | task of the project, current or removed |
| `project_role_id` | role of the project, or a shared template |
| `reporter_id` | member of the project, current or removed |
| `source_node_id` | node of the workflow |
| `source_project_id` | project of this workspace that the caller can read |
| `sprint_id` | sprint of the project |
| `status_id` | task status of the project |
| `target_node_id` | node of the workflow |
| `target_task_id` | task of the project, current or removed |
| `task_id` | task of the project, current or removed |
| `task_type_id` | task type of the project |
| `to_status_id` | task status of the project |
| `version_id` | version of the project |

## Routes (133)

| Route | Method | Checked in path and query | Body fields checked |
|---|---|---|---|
| `(the project itself)` | `DELETE` | — | — |
| `(the project itself)` | `GET` | — | — |
| `(the project itself)` | `PATCH` | — | yes |
| `/agents/{agentId}/chat-sessions/{sessionId}/messages` | `POST` | agentId: agent of the project<br>sessionId: chat session of the agent, owned by the caller | yes |
| `/agents/{agentId}/chat-sessions` | `GET` | agentId: agent of the project | — |
| `/agents/{agentId}/chat-sessions` | `POST` | agentId: agent of the project | yes |
| `/agents/{agentId}/env-vars/{envVarId}` | `DELETE` | agentId: agent of the project<br>envVarId: environment variable of the agent | — |
| `/agents/{agentId}/env-vars/{envVarId}` | `PATCH` | agentId: agent of the project<br>envVarId: environment variable of the agent | yes |
| `/agents/{agentId}/env-vars` | `GET` | agentId: agent of the project | — |
| `/agents/{agentId}/env-vars` | `POST` | agentId: agent of the project | yes |
| `/agents/{agentId}/mcp-servers/{serverId}` | `DELETE` | agentId: agent of the project<br>serverId: MCP server of the agent | — |
| `/agents/{agentId}/mcp-servers/{serverId}` | `PATCH` | agentId: agent of the project<br>serverId: MCP server of the agent | yes |
| `/agents/{agentId}/mcp-servers` | `GET` | agentId: agent of the project | — |
| `/agents/{agentId}/mcp-servers` | `POST` | agentId: agent of the project | yes |
| `/agents/{agentId}/skills/{skillId}` | `DELETE` | agentId: agent of the project<br>skillId: skill of the agent | — |
| `/agents/{agentId}/skills/{skillId}` | `PATCH` | agentId: agent of the project<br>skillId: skill of the agent | yes |
| `/agents/{agentId}/skills` | `GET` | agentId: agent of the project | — |
| `/agents/{agentId}/skills` | `POST` | agentId: agent of the project | yes |
| `/agents/{agentId}` | `DELETE` | agentId: agent of the project | — |
| `/agents/{agentId}` | `GET` | agentId: agent of the project | — |
| `/agents/{agentId}` | `PATCH` | agentId: agent of the project | yes |
| `/agents` | `GET` | — | — |
| `/agents` | `POST` | — | yes |
| `/components/{componentId}` | `DELETE` | componentId: component of the project | — |
| `/components/{componentId}` | `PATCH` | componentId: component of the project | yes |
| `/components` | `GET` | — | — |
| `/components` | `POST` | — | yes |
| `/conversations/{conversationId}/events` | `GET` | conversationId: conversation of the project, and the caller's own if it is a chat | — |
| `/conversations/{conversationId}/heartbeat` | `POST` | conversationId: conversation of the project, and the caller's own if it is a chat | yes |
| `/conversations/{conversationId}/messages` | `POST` | conversationId: conversation of the project, and the caller's own if it is a chat | yes |
| `/conversations/{conversationId}/pause` | `POST` | conversationId: conversation of the project, and the caller's own if it is a chat | yes |
| `/conversations/{conversationId}/stop` | `POST` | conversationId: conversation of the project, and the caller's own if it is a chat | yes |
| `/conversations/{conversationId}` | `GET` | conversationId: conversation of the project, and the caller's own if it is a chat | — |
| `/conversations` | `GET` | — | — |
| `/copy-config` | `POST` | — | yes |
| `/custom-fields/{fieldId}` | `DELETE` | fieldId: custom field of the project | — |
| `/custom-fields/{fieldId}` | `GET` | fieldId: custom field of the project | — |
| `/custom-fields/{fieldId}` | `PATCH` | fieldId: custom field of the project | yes |
| `/custom-fields` | `GET` | — | — |
| `/custom-fields` | `POST` | — | yes |
| `/members/me/permissions` | `GET` | — | — |
| `/members/{memberId}` | `DELETE` | memberId: member of the project | — |
| `/members/{memberId}` | `PATCH` | memberId: member of the project | yes |
| `/members` | `GET` | — | — |
| `/members` | `POST` | — | yes |
| `/roles/{roleId}` | `DELETE` | roleId: role of the project | — |
| `/roles/{roleId}` | `PATCH` | roleId: role of the project | yes |
| `/roles` | `GET` | — | — |
| `/roles` | `POST` | — | yes |
| `/sprints/{sprintId}/complete` | `POST` | sprintId: sprint of the project | yes |
| `/sprints/{sprintId}` | `DELETE` | sprintId: sprint of the project | — |
| `/sprints/{sprintId}` | `GET` | sprintId: sprint of the project | — |
| `/sprints/{sprintId}` | `PATCH` | sprintId: sprint of the project | yes |
| `/sprints` | `GET` | — | — |
| `/sprints` | `POST` | — | yes |
| `/status-transitions/{transitionId}` | `DELETE` | transitionId: status transition of the project | — |
| `/status-transitions` | `GET` | — | — |
| `/status-transitions` | `POST` | — | yes |
| `/task-statuses/positions` | `PUT` | — | yes |
| `/task-statuses/{statusId}/set-default` | `PUT` | statusId: task status of the project | yes |
| `/task-statuses/{statusId}` | `DELETE` | statusId: task status of the project | — |
| `/task-statuses/{statusId}` | `PATCH` | statusId: task status of the project | yes |
| `/task-statuses` | `GET` | — | — |
| `/task-statuses` | `POST` | — | yes |
| `/task-types/{typeId}/set-default` | `PUT` | typeId: task type of the project | yes |
| `/task-types/{typeId}` | `DELETE` | typeId: task type of the project | — |
| `/task-types/{typeId}` | `PATCH` | typeId: task type of the project | yes |
| `/task-types` | `GET` | — | — |
| `/task-types` | `POST` | — | yes |
| `/tasks/by-number/{taskNumber}` | `GET` | taskNumber: lookup by project and number | — |
| `/tasks/{taskId}/activities/comments/{commentId}` | `DELETE` | taskId: task of the project<br>commentId: comment of the task | — |
| `/tasks/{taskId}/activities/comments/{commentId}` | `PATCH` | taskId: task of the project<br>commentId: comment of the task | yes |
| `/tasks/{taskId}/activities/comments` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}/activities` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}/attachments/complete-upload` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}/attachments/initiate-upload` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}/attachments/{attachmentId}/download-url` | `GET` | taskId: task of the project<br>attachmentId: attachment of the task | — |
| `/tasks/{taskId}/attachments/{attachmentId}` | `DELETE` | taskId: task of the project<br>attachmentId: attachment of the task | — |
| `/tasks/{taskId}/attachments` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}/links/{linkId}` | `DELETE` | taskId: task of the project<br>linkId: link of the task | — |
| `/tasks/{taskId}/links` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}/links` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}/wiki-links/{recordId}` | `DELETE` | taskId: task of the project<br>recordId: wiki link of the task | — |
| `/tasks/{taskId}/wiki-links` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}/wiki-links` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}/workflows` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}/worklogs/{worklogId}` | `DELETE` | taskId: task of the project<br>worklogId: worklog of the task | — |
| `/tasks/{taskId}/worklogs` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}/worklogs` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}/write-with-ai` | `POST` | taskId: task of the project | yes |
| `/tasks/{taskId}` | `DELETE` | taskId: task of the project | — |
| `/tasks/{taskId}` | `GET` | taskId: task of the project | — |
| `/tasks/{taskId}` | `PATCH` | taskId: task of the project | yes |
| `/tasks` | `GET` | — | — |
| `/tasks` | `POST` | — | yes |
| `/versions/{versionId}` | `DELETE` | versionId: version of the project | — |
| `/versions/{versionId}` | `PATCH` | versionId: version of the project | yes |
| `/versions` | `GET` | — | — |
| `/versions` | `POST` | — | yes |
| `/views/positions` | `PUT` | ?sprint_id: sprint of the project | yes |
| `/views/{viewId}/task-positions/{taskId}` | `PUT` | viewId: view of the project<br>taskId: task of the project<br>?sprint_id: sprint of the project | yes |
| `/views/{viewId}/task-positions` | `GET` | viewId: view of the project<br>?sprint_id: sprint of the project | — |
| `/views/{viewId}/task-positions` | `PUT` | viewId: view of the project<br>?sprint_id: sprint of the project | yes |
| `/views/{viewId}` | `DELETE` | viewId: view of the project<br>?sprint_id: sprint of the project | — |
| `/views/{viewId}` | `GET` | viewId: view of the project<br>?sprint_id: sprint of the project | — |
| `/views/{viewId}` | `PATCH` | viewId: view of the project<br>?sprint_id: sprint of the project | yes |
| `/views` | `GET` | ?sprint_id: sprint of the project | — |
| `/views` | `POST` | ?sprint_id: sprint of the project | yes |
| `/wiki-space/pages/{recordId}` | `DELETE` | recordId: wiki space service: the page is in the project's own space | — |
| `/wiki-space/pages/{recordId}` | `PATCH` | recordId: wiki space service: the page is in the project's own space | yes |
| `/wiki-space/pages` | `POST` | — | yes |
| `/wiki-space/search` | `GET` | — | — |
| `/wiki-space/tree` | `GET` | — | — |
| `/wiki-space` | `GET` | — | — |
| `/wiki-space` | `PATCH` | — | yes |
| `/workflows/{workflowId}/activate` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}/archive` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}/edges/{edgeId}` | `DELETE` | workflowId: workflow of the project<br>edgeId: edge of the workflow | — |
| `/workflows/{workflowId}/edges` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}/nodes/{nodeId}` | `DELETE` | workflowId: workflow of the project<br>nodeId: node of the workflow | — |
| `/workflows/{workflowId}/nodes/{nodeId}` | `PATCH` | workflowId: workflow of the project<br>nodeId: node of the workflow | yes |
| `/workflows/{workflowId}/nodes` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}/revert-to-draft` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}/status-rules/{ruleId}` | `DELETE` | workflowId: workflow of the project<br>ruleId: status rule of the workflow | — |
| `/workflows/{workflowId}/status-rules` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}/status-transitions/{transitionId}` | `DELETE` | workflowId: workflow of the project<br>transitionId: status transition of the workflow | — |
| `/workflows/{workflowId}/status-transitions` | `POST` | workflowId: workflow of the project | yes |
| `/workflows/{workflowId}` | `DELETE` | workflowId: workflow of the project | — |
| `/workflows/{workflowId}` | `GET` | workflowId: workflow of the project | — |
| `/workflows/{workflowId}` | `PATCH` | workflowId: workflow of the project | yes |
| `/workflows` | `GET` | — | — |
| `/workflows` | `POST` | — | yes |
| `/worklogs` | `GET` | — | — |
