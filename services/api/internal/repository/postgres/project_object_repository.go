package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	projectobjectdom "github.com/Paca-AI/api/internal/domain/projectobject"
	"github.com/Paca-AI/api/internal/platform/database"
)

// idsParam expands $1, a comma-separated list of already-parsed UUIDs.
const idsParam = `ANY(string_to_array($1, ',')::uuid[])`

// ownedByProject counts rows of a table that carries project_id itself.
func ownedByProject(table string) string {
	return `SELECT count(*) FROM ` + table + ` WHERE id = ` + idsParam + ` AND project_id = $2::uuid`
}

// ownedByParent counts child rows of $3, whose own project must be $2 as well.
func ownedByParent(childTable, parentTable, parentColumn string) string {
	return `SELECT count(*) FROM ` + childTable + ` c JOIN ` + parentTable + ` p ON p.id = c.` + parentColumn + `
		WHERE c.id = ` + idsParam + ` AND p.project_id = $2::uuid AND p.id = $3::uuid`
}

func ownedByTask(table string) string { return ownedByParent(table, "tasks", "task_id") }

func ownedByWorkflow(table string) string { return ownedByParent(table, "workflows", "workflow_id") }

func ownedByAgent(table string) string { return ownedByParent(table, "agents", "agent_id") }

// projectObjectQueries takes $1 ids and $2 project id.
var projectObjectQueries = map[projectobjectdom.Kind]string{
	projectobjectdom.KindMember:           ownedByProject(database.CurrentProjectMembers + " pm"),
	projectobjectdom.KindReferencedMember: ownedByProject("project_members"),
	projectobjectdom.KindRole:             ownedByProject("project_roles"),
	projectobjectdom.KindAssignableRole: `SELECT count(*) FROM project_roles
		WHERE id = ` + idsParam + ` AND (project_id = $2::uuid OR project_id IS NULL)`,
	projectobjectdom.KindTaskType:         ownedByProject("task_types"),
	projectobjectdom.KindTaskStatus:       ownedByProject("task_statuses"),
	projectobjectdom.KindStatusTransition: ownedByProject("status_transitions"),
	projectobjectdom.KindCustomField:      ownedByProject("custom_field_definitions"),
	projectobjectdom.KindSprint:           ownedByProject("sprints"),
	projectobjectdom.KindView:             ownedByProject("sprint_views"),
	projectobjectdom.KindVersion:          ownedByProject("versions"),
	projectobjectdom.KindComponent:        ownedByProject("components"),
	projectobjectdom.KindTask:             ownedByProject("tasks") + ` AND deleted_at IS NULL`,
	projectobjectdom.KindReferencedTask:   ownedByProject("tasks"),
	projectobjectdom.KindWorkflow:         ownedByProject("workflows") + ` AND deleted_at IS NULL`,
	projectobjectdom.KindAgent:            ownedByProject("agents") + ` AND deleted_at IS NULL`,
	projectobjectdom.KindConversation:     ownedByProject("agent_conversations"),
}

// childObjectQueries takes $1 ids, $2 project id and $3 parent id.
var childObjectQueries = map[projectobjectdom.Kind]string{
	projectobjectdom.KindTaskComment: ownedByTask("task_activities") + ` AND c.deleted_at IS NULL`,
	projectobjectdom.KindTaskLink: `SELECT count(*) FROM task_links c
		JOIN tasks p ON p.id IN (c.source_task_id, c.target_task_id)
		WHERE c.id = ` + idsParam + ` AND p.project_id = $2::uuid AND p.id = $3::uuid`,
	// Wiki record ids are opaque strings, looked up one at a time.
	projectobjectdom.KindTaskWikiLink: `SELECT count(*) FROM task_wiki_links c JOIN tasks p ON p.id = c.task_id
		WHERE c.wiki_record_id = $1 AND p.project_id = $2::uuid AND p.id = $3::uuid`,
	projectobjectdom.KindTaskWorklog:    ownedByTask("task_worklogs"),
	projectobjectdom.KindTaskAttachment: ownedByTask("task_attachments"),
	// An upload has no attachment row yet; its storage key, written by the
	// server when the upload starts, is what ties it to the task.
	projectobjectdom.KindTaskUpload: `SELECT count(*) FROM files c
		JOIN tasks p ON starts_with(c.storage_key, 'tasks/' || p.id::text || '/' || c.id::text || '/')
		WHERE c.id = ` + idsParam + ` AND p.project_id = $2::uuid AND p.id = $3::uuid`,
	projectobjectdom.KindWorkflowNode:       ownedByWorkflow("workflow_nodes"),
	projectobjectdom.KindWorkflowEdge:       ownedByWorkflow("workflow_edges"),
	projectobjectdom.KindWorkflowStatusRule: ownedByWorkflow("workflow_status_rules"),
	projectobjectdom.KindWorkflowTransition: ownedByWorkflow("workflow_status_transitions"),
	projectobjectdom.KindAgentMCPServer:     ownedByAgent("agent_mcp_servers"),
	projectobjectdom.KindAgentSkill:         ownedByAgent("agent_skills"),
	projectobjectdom.KindAgentEnvVar:        ownedByAgent("agent_environment_variables"),
	projectobjectdom.KindAgentChatSession:   ownedByAgent("agent_chat_sessions") + ` AND c.project_id = $2::uuid`,
}

// ProjectObjectRepository is the sqlx implementation of
// projectobjectdom.Repository.
type ProjectObjectRepository struct {
	db *sqlx.DB
}

// NewProjectObjectRepository returns a new ProjectObjectRepository.
func NewProjectObjectRepository(db *sqlx.DB) *ProjectObjectRepository {
	return &ProjectObjectRepository{db: db}
}

// AllBelong implements projectobjectdom.Repository.
func (r *ProjectObjectRepository) AllBelong(ctx context.Context, q projectobjectdom.Query) (bool, error) {
	if len(q.IDs) == 0 {
		return true, nil
	}
	query, args, err := projectObjectSQL(q)
	if err != nil {
		return false, err
	}
	var found int
	if err := r.db.GetContext(ctx, &found, query, args...); err != nil {
		return false, fmt.Errorf("project object repo: %s: %w", q.Kind, err)
	}
	return found == len(q.IDs), nil
}

// projectObjectSQL picks the statement and arguments for q. An unknown kind or
// a missing parent is an error, never a pass.
func projectObjectSQL(q projectobjectdom.Query) (string, []any, error) {
	ids := strings.Join(q.IDs, ",")
	if q.Kind == projectobjectdom.KindSourceProject {
		return `SELECT count(*) FROM projects WHERE id = ` + idsParam + ` AND deleted_at IS NULL`, []any{ids}, nil
	}
	if query, ok := projectObjectQueries[q.Kind]; ok {
		return query, []any{ids, q.ProjectID.String()}, nil
	}
	if query, ok := childObjectQueries[q.Kind]; ok {
		if q.ParentID == uuid.Nil {
			return "", nil, fmt.Errorf("project object repo: %s: parent id is required", q.Kind)
		}
		return query, []any{ids, q.ProjectID.String(), q.ParentID.String()}, nil
	}
	return "", nil, fmt.Errorf("project object repo: unknown kind %q", q.Kind)
}
