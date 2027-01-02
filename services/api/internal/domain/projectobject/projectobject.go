// Package projectobjectdom names the objects that live inside a project and
// the one question the HTTP layer asks about them: do they really belong to
// the project (and to the parent object) named in the request? (ADR-039 A2)
package projectobjectdom

import (
	"context"

	"github.com/google/uuid"
)

// Kind is a type of object that belongs to exactly one project.
type Kind string

// Objects that hang directly off a project.
const (
	KindMember           Kind = "member of the project"
	KindRole             Kind = "role of the project"
	KindTaskType         Kind = "task type of the project"
	KindTaskStatus       Kind = "task status of the project"
	KindStatusTransition Kind = "status transition of the project"
	KindCustomField      Kind = "custom field of the project"
	KindSprint           Kind = "sprint of the project"
	KindView             Kind = "view of the project"
	KindVersion          Kind = "version of the project"
	KindComponent        Kind = "component of the project"
	KindTask             Kind = "task of the project"
	KindWorkflow         Kind = "workflow of the project"
	KindAgent            Kind = "agent of the project"
	KindConversation     Kind = "conversation of the project, and the caller's own if it is a chat"
)

// Objects that belong to a parent object inside the project. Query.ParentID
// must name that parent.
const (
	KindTaskComment        Kind = "comment of the task"
	KindTaskLink           Kind = "link of the task"
	KindTaskWikiLink       Kind = "wiki link of the task"
	KindTaskWorklog        Kind = "worklog of the task"
	KindTaskAttachment     Kind = "attachment of the task"
	KindTaskUpload         Kind = "upload started on the task"
	KindWorkflowNode       Kind = "node of the workflow"
	KindWorkflowEdge       Kind = "edge of the workflow"
	KindWorkflowStatusRule Kind = "status rule of the workflow"
	KindWorkflowTransition Kind = "status transition of the workflow"
	KindAgentMCPServer     Kind = "MCP server of the agent"
	KindAgentSkill         Kind = "skill of the agent"
	KindAgentEnvVar        Kind = "environment variable of the agent"
	KindAgentChatSession   Kind = "chat session of the agent, owned by the caller"
)

// Looser variants for ids a write names in its body. They prove ownership only:
// a role may also be a shared template, and a stored task may legitimately
// still name a member or task that was removed since.
const (
	KindAssignableRole   Kind = "role of the project, or a shared template"
	KindReferencedMember Kind = "member of the project, current or removed"
	KindReferencedTask   Kind = "task of the project, current or removed"
)

// KindSourceProject is another project named in a body. The repository answers
// only that it exists in this tenant's database; whether the caller may read
// it is a permission check the HTTP layer adds.
const KindSourceProject Kind = "project of this workspace that the caller can read"

// Query asks whether every id in IDs is a Kind that belongs to ProjectID.
type Query struct {
	Kind      Kind
	ProjectID uuid.UUID
	// ParentID is the id of the parent object; required by the parent-scoped
	// kinds and ignored by the others.
	ParentID uuid.UUID
	// IDs must not contain duplicates.
	IDs []string
	// Caller is who is asking; required by the kinds that are OwnedByCaller and
	// ignored by the others.
	Caller Caller
}

// Caller is the person or agent behind a request. The zero Caller is a visitor,
// who owns nothing.
type Caller struct {
	// ID is a user id, or an agent id when IsAgent is set.
	ID      uuid.UUID
	IsAgent bool
}

// OwnedByCaller reports whether an object of this kind may belong to one member
// of the project. Such an object exists for that member only.
func (k Kind) OwnedByCaller() bool {
	return k == KindAgentChatSession || k == KindConversation
}

// Repository answers ownership queries.
type Repository interface {
	// AllBelong reports whether every id in q.IDs satisfies q. A missing object
	// and an object of another project are both "false": callers cannot tell
	// them apart, and neither can the client.
	AllBelong(ctx context.Context, q Query) (bool, error)
}
