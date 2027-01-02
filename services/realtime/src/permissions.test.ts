import { expect, test } from "bun:test";
import { eventNamespace } from "./permissions.ts";

test("a plugin's event goes to those who may read the project's tasks", () => {
	expect(eventNamespace("plugin.com.paca.bdd.scenario_created")).toBe("tasks");
	// The plugin's own part of the name does not choose the room.
	expect(eventNamespace("plugin.com.paca.workflow.updated")).toBe("tasks");
	expect(eventNamespace("plugins.updated")).toBeUndefined();
	expect(eventNamespace("unknown.updated")).toBeUndefined();
});
