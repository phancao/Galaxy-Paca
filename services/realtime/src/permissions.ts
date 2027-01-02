// Namespace-based permission model.
//
// Instead of checking permissions on every received message, sockets are placed
// into namespace-scoped rooms at join time:
//
//   project:<projectId>:tasks      — receives all task.* events
//   project:<projectId>:workflows  — receives all workflow.* graph events
//
// Room membership is determined once when the client emits "join": the server
// fetches the user's project permissions, then joins only the rooms the user is
// allowed to see.  The Pub/Sub subscriber routes events directly to the correct
// room with a plain io.to(room).emit() — no per-socket checks needed.

// EventNamespace identifies the permission-gated sub-domains.
export type EventNamespace = "tasks" | "workflows";

// NAMESPACE_PERMISSIONS maps each namespace to the project permission required
// to receive events in that namespace.
export const NAMESPACE_PERMISSIONS: Record<EventNamespace, string> = {
	tasks: "tasks.read",
	workflows: "workflows.read",
};

// Every room name begins with the tenant it belongs to.
//
// Project and user ids are UUIDs, so two tenants would almost certainly never
// collide by accident — and "almost certainly never" is not isolation, it is
// a coincidence we would be relying on. One process now fans out events for
// several workspaces over one Socket.IO server; the tenant in the room name
// is what makes a cross-tenant delivery impossible rather than improbable.
export function tenantRoomPrefix(tenant: string): string {
	return tenant ? `t:${tenant}|` : "";
}

// projectRoomName returns the Socket.IO room name for a project + namespace pair.
export function projectRoomName(
	tenant: string,
	projectId: string,
	namespace: EventNamespace,
): string {
	return `${tenantRoomPrefix(tenant)}project:${projectId}:${namespace}`;
}

// userNotificationRoom returns the room a person's notifications land in.
export function userNotificationRoom(tenant: string, userId: string): string {
	return `${tenantRoomPrefix(tenant)}user:${userId}:notifications`;
}

// eventNamespace infers the namespace from the event type prefix.
// Returns undefined for unknown event types.
export function eventNamespace(type: string): EventNamespace | undefined {
	if (type.startsWith("task.")) return "tasks";
	// github.branch.* and github.pr.* events are delivered to the tasks room
	// because they are task-scoped and require the same tasks.read permission.
	if (type.startsWith("github.")) return "tasks";
	// agent.* events are task-scoped (conversation started/finished/events) and
	// require the same tasks.read permission.
	if (type.startsWith("agent.")) return "tasks";
	// plugin.<plugin>.* events carry what a plugin recorded or announced in one
	// project. The API sets the prefix and the project.
	if (type.startsWith("plugin.")) return "tasks";
	// workflow.assigned is task-scoped (the automation engine reassigning a
	// task) — special-cased ahead of the generic workflow.* rule below so it
	// routes on tasks.read rather than workflows.read.
	if (type === "workflow.assigned") return "tasks";
	// All other workflow.* events describe changes to the workflow graph
	// itself (nodes, edges, rules, transitions, lifecycle) and require
	// workflows.read — a permission distinct from tasks.read.
	if (type.startsWith("workflow.")) return "workflows";
	return undefined;
}

// hasProjectPermission checks whether a permission map grants the requested
// permission.  Wildcard permissions are honoured:
//
//   "*"        → grants everything
//   "tasks.*"  → grants "tasks.read", "tasks.write", etc.
export function hasProjectPermission(
	permissions: Record<string, boolean>,
	required: string,
): boolean {
	if (permissions["*"] === true) return true;
	if (permissions[required] === true) return true;

	// Check the namespace wildcard (e.g. "tasks.*" covers "tasks.read").
	const dotIdx = required.lastIndexOf(".");
	if (dotIdx !== -1) {
		const wildcard = `${required.slice(0, dotIdx)}.*`;
		if (permissions[wildcard] === true) return true;
	}

	return false;
}
