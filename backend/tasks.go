package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Task requests: one agent asks (via the request_task MCP tool) for another project's agent to do
// some work. Nothing runs until the user approves it in the UI; approving types the task into that
// project's own Claude session (starting one if needed), so it runs with that session's normal
// permission prompts. Requests are persisted so they survive a restart.
//
// Lifecycle: pending -> approved -> done | failed (or pending -> rejected). The receiving agent
// closes the loop with the report_result MCP tool; the requester follows up with task_status.

const maxPendingPerProject = 5

func taskLimit() int {
	if n, err := strconv.Atoi(env("TASK_LIMIT", "3")); err == nil && n > 0 {
		return n
	}
	return 3
}

type task struct {
	ID        int64   `json:"id"`
	From      string  `json:"from"`
	ToProject int64   `json:"toProject"`
	To        string  `json:"to"`
	Body      string  `json:"body"`
	CreatedAt int64   `json:"createdAt"`
	Status    string  `json:"status"`
	Result    string  `json:"result,omitempty"`
	PRURL     string  `json:"prUrl,omitempty"`
	Finished  int64   `json:"finishedAt,omitempty"`
	PlanID    int64   `json:"planId,omitempty"`
	DependsOn []int64 `json:"dependsOn,omitempty"` // only filled in by /api/plans
}

const taskCols = `t.id, t.from_name, t.to_project, p.name, t.body, t.created_at, t.status, t.result, t.pr_url, t.finished_at, t.plan_id`

func scanTask(s interface{ Scan(...any) error }) (t task, err error) {
	err = s.Scan(&t.ID, &t.From, &t.ToProject, &t.To, &t.Body, &t.CreatedAt, &t.Status, &t.Result, &t.PRURL, &t.Finished, &t.PlanID)
	return
}

// recentTasks lists handled tasks (approved, done, failed), newest first.
func recentTasks() []task {
	out := []task{}
	rows, err := db.Query(`SELECT ` + taskCols + ` FROM tasks t JOIN projects p ON p.id = t.to_project WHERE t.status IN ('approved','done','failed','blocked','cancelled') ORDER BY t.id DESC LIMIT 50`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		if t, err := scanTask(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func pendingTasks() []task {
	out := []task{}
	rows, err := db.Query(`SELECT ` + taskCols + ` FROM tasks t JOIN projects p ON p.id = t.to_project WHERE t.status = 'pending' ORDER BY t.id`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		if t, err := scanTask(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func createTask(fromKey, from string, to project, body string) (int64, error) {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE to_project = ? AND status = 'pending'`, to.ID).Scan(&n)
	if n >= maxPendingPerProject {
		return 0, fmt.Errorf("%s already has %d task requests waiting for the user's approval. Don't queue more; tell the user instead.", to.Name, n)
	}
	res, err := db.Exec(`INSERT INTO tasks (from_key, from_name, to_project, body, created_at) VALUES (?, ?, ?, ?, ?)`, fromKey, from, to.ID, body, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// requestTask is the request_task MCP tool.
func requestTask(s *askSess, name, body string) (string, error) {
	name, body = strings.TrimSpace(name), strings.TrimSpace(body)
	if name == "" || body == "" {
		return "", errors.New("Both project and task are required.")
	}
	if len(body) > 4000 {
		return "", errors.New("The task is too long (max 4000 characters). Put the details in a file in your repo and point to it.")
	}
	target := findProject(name)
	if target == nil {
		return "", fmt.Errorf("No project named %q. Use list_projects to see the options.", name)
	}
	if "p"+strconv.FormatInt(target.ID, 10) == s.callerKey {
		return "", errors.New("That is your own project — do the work yourself.")
	}
	s.mu.Lock()
	if s.tasks >= taskLimit() {
		s.mu.Unlock()
		return "", fmt.Errorf("Task request limit reached (%d per session). Tell the user what you still need from %s instead.", taskLimit(), target.Name)
	}
	s.tasks++
	s.mu.Unlock()
	id, err := createTask(s.callerKey, s.callerName, *target, body)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Task #%d queued for %s. It only runs if the user approves it in the app. Carry on, tell the user you requested it, and check progress later with task_status (task_id %d).", id, target.Name, id), nil
}

func handleListTasks(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("handled") == "1" {
		writeJSON(w, recentTasks())
		return
	}
	writeJSON(w, pendingTasks())
}

// finishTask closes an approved task as done or failed. toProject > 0 restricts it to that
// receiving project (the MCP path); 0 means the user is doing it from the UI.
func finishTask(id int64, toProject int64, status, result, prURL string) error {
	if status != "done" && status != "failed" {
		return errors.New(`status must be "done" or "failed".`)
	}
	if len(result) > 4000 {
		result = result[:4000] + "…(truncated)"
	}
	q := `UPDATE tasks SET status = ?, result = ?, pr_url = ?, finished_at = ? WHERE id = ? AND status = 'approved'`
	args := []any{status, result, prURL, time.Now().Unix(), id}
	if toProject > 0 {
		q += ` AND to_project = ?`
		args = append(args, toProject)
	}
	res, err := db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("Task #%d is not an approved task for your project (unknown id, not approved yet, or already reported).", id)
	}
	settleDependents()
	return nil
}

// reportResult is the report_result MCP tool, called by the agent that was given the task.
func reportResult(s *askSess, id int64, status, summary, prURL string) (string, error) {
	if !strings.HasPrefix(s.callerKey, "p") {
		return "", errors.New("Only a project's own session can report a result.")
	}
	pid, err := strconv.ParseInt(s.callerKey[1:], 10, 64)
	if err != nil {
		return "", errors.New("Only a project's own session can report a result.")
	}
	if err := finishTask(id, pid, status, strings.TrimSpace(summary), strings.TrimSpace(prURL)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Task #%d marked %s.", id, status), nil
}

// taskStatus is the task_status MCP tool: only tasks the caller itself requested are visible.
func taskStatus(s *askSess, id int64) (string, error) {
	q := `SELECT ` + taskCols + ` FROM tasks t JOIN projects p ON p.id = t.to_project WHERE t.from_key = ?`
	args := []any{s.callerKey}
	if id > 0 {
		q += ` AND t.id = ?`
		args = append(args, id)
	}
	rows, err := db.Query(q+` ORDER BY t.id DESC LIMIT 20`, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "#%d -> %s: %s", t.ID, t.To, t.Status)
		if t.PlanID > 0 {
			fmt.Fprintf(&b, " [plan %d]", t.PlanID)
		}
		if t.PRURL != "" {
			fmt.Fprintf(&b, " (PR: %s)", t.PRURL)
		}
		if t.Result != "" {
			fmt.Fprintf(&b, "\n  Result: %s", t.Result)
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "No matching task requests from your project.", nil
	}
	return b.String(), nil
}

func handleFinishTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Status string `json:"status"`
		Result string `json:"result"`
	}
	if err != nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body) != nil {
		writeErr(w, 400, "Bad request")
		return
	}
	if err := finishTask(id, 0, body.Status, strings.TrimSpace(body.Result), ""); err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func handleRejectTask(w http.ResponseWriter, r *http.Request) {
	res, err := db.Exec(`UPDATE tasks SET status = 'rejected' WHERE id = ? AND status = 'pending'`, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, 404, "Task not found (already handled?)")
		return
	}
	settleDependents()
	writeJSON(w, map[string]bool{"ok": true})
}

func handleApproveTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, err := scanTask(db.QueryRow(`SELECT `+taskCols+` FROM tasks t JOIN projects p ON p.id = t.to_project WHERE t.id = ? AND t.status = 'pending'`, id))
	if err != nil {
		writeErr(w, 404, "Task not found (already handled?)")
		return
	}
	// Claim it first so a double click can't deliver it twice; put it back if delivery fails.
	res, err := db.Exec(`UPDATE tasks SET status = 'approved' WHERE id = ? AND status = 'pending'`, id)
	if err != nil {
		fail(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, 409, "Task was already handled")
		return
	}
	proj, err := getProject(strconv.FormatInt(t.ToProject, 10))
	if err == nil {
		var started bool
		started, err = deliverToSession(proj, fmt.Sprintf("Task #%d requested by the %s project's agent, approved by the user:\n\n%s\n\nWhen you are done (or cannot do it), call the report_result tool with task_id %d, status \"done\" or \"failed\", a short summary and the PR URL if you opened one.", t.ID, t.From, t.Body, t.ID))
		if err == nil {
			writeJSON(w, map[string]any{"ok": true, "started": started})
			return
		}
	}
	db.Exec(`UPDATE tasks SET status = 'pending' WHERE id = ?`, id)
	fail(w, err)
}

// deliverToSession gives msg to the project's Claude session: typed in as a paste if one is running,
// otherwise a new session is started with it as the first prompt.
func deliverToSession(p project, msg string) (started bool, err error) {
	key := "p" + strconv.FormatInt(p.ID, 10)
	sessionsMu.Lock()
	s := sessions[key]
	if s == nil {
		args := []string{}
		if p.Model != "" {
			args = append(args, "--model", p.Model)
		}
		args = append(args, orchestratorArgs(p)...)
		args = append(args, msg) // positional prompt: an interactive session that starts with it
		s, err = startPTY(key, p.Dir, args, 100, 30)
		if err != nil {
			sessionsMu.Unlock()
			return false, err
		}
		sessions[key] = s
		sessionsMu.Unlock()
		return true, nil
	}
	sessionsMu.Unlock()
	// Bracketed paste keeps newlines from submitting early; Enter follows once it has been taken in.
	if _, err = s.ptmx.Write([]byte("\x1b[200~" + msg + "\x1b[201~")); err != nil {
		return false, err
	}
	time.Sleep(300 * time.Millisecond)
	_, err = s.ptmx.Write([]byte("\r"))
	return false, err
}
