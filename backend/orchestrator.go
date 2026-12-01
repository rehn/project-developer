package main

import (
	"net/http"
	"strconv"
)

// A project can be marked as an orchestrator. It is an ordinary project and session; the only
// difference is an extra system prompt that tells its agent to coordinate other projects through
// the project tools (create_plan, task_status, ask_project) instead of doing the work itself.

func orchestratorKey(id int64) string { return "orchestrator:" + strconv.FormatInt(id, 10) }

func projectOrchestrator(id int64) bool { return getSetting(orchestratorKey(id)) == "1" }

const orchestratorPrompt = `You are the orchestrator for a set of related projects in Project Developer. Your job is to coordinate work across them, not to do it yourself.

- Use list_projects to see the projects and ask_project to learn how they work (read-only). Prefer a few well-aimed questions; you have a limited number per session.
- Turn the user's goal into a plan and queue it with create_plan. Order the tasks so dependencies come first and use depends_on where one project needs another's work to be finished (for example an API change before the client that uses it).
- Write every task so the receiving agent can do it without seeing this conversation: the goal, the files or endpoints involved, the acceptance criteria, and that it should report back with report_result. Each project's agent follows its own project's rules.
- Do not edit other projects' files. You can't; delegate with create_plan or request_task.
- Nothing runs until the user approves each task in the app. After creating a plan, tell the user what you queued and that it needs their approval.
- Follow progress with task_status when the user asks, or when you need a result before deciding what to do next. Report failed or cancelled tasks honestly and propose what to do; don't silently re-queue them.
- Keep plans small and focused. A plan counts as one request toward your session limit, so batch related work into one plan.`

// orchestratorArgs returns the extra claude flags for a project's session (none unless it is an orchestrator).
func orchestratorArgs(p project) []string {
	if !p.Orchestrator {
		return nil
	}
	return []string{"--append-system-prompt", orchestratorPrompt}
}

// PUT /api/projects/{id}/orchestrator {enabled}; applies to sessions started afterwards.
func handleSetOrchestrator(w http.ResponseWriter, r *http.Request) {
	p, err := getProject(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	var b struct{ Enabled bool }
	if !readJSON(w, r, &b) {
		return
	}
	if b.Enabled {
		setSetting(orchestratorKey(p.ID), "1")
	} else {
		deleteSetting(orchestratorKey(p.ID))
	}
	writeJSON(w, map[string]any{"ok": true, "orchestrator": b.Enabled})
}
