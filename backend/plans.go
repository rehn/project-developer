package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Plans: a set of task requests with dependencies between them, created in one go by an
// orchestrating agent. Tasks without dependencies are queued for the user's approval like any
// request_task; the rest wait as 'blocked' and move to 'pending' once everything they depend on
// is done. If a dependency fails or is rejected, its dependents are 'cancelled'.

const maxPlanTasks = 20

type planTask struct {
	Key       string   `json:"key"`
	Project   string   `json:"project"`
	Task      string   `json:"task"`
	DependsOn []string `json:"depends_on"`
}

// createPlan is the create_plan MCP tool. A task may only depend on tasks listed before it, which
// rules out cycles. The whole plan counts as one request toward the session's TASK_LIMIT.
func createPlan(s *askSess, title string, items []planTask) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(items) == 0 {
		return "", errors.New("A plan needs a title and at least one task.")
	}
	if len(items) > maxPlanTasks {
		return "", fmt.Errorf("A plan can have at most %d tasks.", maxPlanTasks)
	}
	targets := make([]project, len(items))
	seen := map[string]bool{}
	firstPending := map[int64]int{} // tasks that start out pending, per target project
	for i, it := range items {
		it.Key, it.Task = strings.TrimSpace(it.Key), strings.TrimSpace(it.Task)
		items[i] = it
		if it.Key == "" || it.Task == "" {
			return "", fmt.Errorf("Task %d needs both a key and a task description.", i+1)
		}
		if seen[it.Key] {
			return "", fmt.Errorf("Duplicate task key %q.", it.Key)
		}
		if len(it.Task) > 4000 {
			return "", fmt.Errorf("Task %q is too long (max 4000 characters).", it.Key)
		}
		t := findProject(strings.TrimSpace(it.Project))
		if t == nil {
			return "", fmt.Errorf("Task %q: no project named %q. Use list_projects to see the options.", it.Key, it.Project)
		}
		if "p"+strconv.FormatInt(t.ID, 10) == s.callerKey {
			return "", fmt.Errorf("Task %q targets your own project — do that work yourself.", it.Key)
		}
		for _, d := range it.DependsOn {
			if !seen[d] {
				return "", fmt.Errorf("Task %q depends on %q, which must be listed before it.", it.Key, d)
			}
		}
		seen[it.Key] = true
		targets[i] = *t
		if len(it.DependsOn) == 0 {
			firstPending[t.ID]++
		}
	}
	for id, n := range firstPending {
		var have int
		db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE to_project = ? AND status = 'pending'`, id).Scan(&have)
		if have+n > maxPendingPerProject {
			return "", fmt.Errorf("That plan would put %d task requests waiting for approval on one project (max %d). Tell the user instead.", have+n, maxPendingPerProject)
		}
	}

	s.mu.Lock()
	if s.tasks >= taskLimit() {
		s.mu.Unlock()
		return "", fmt.Errorf("Task request limit reached (%d per session). Tell the user what you still need instead.", taskLimit())
	}
	s.tasks++
	s.mu.Unlock()

	tx, err := db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	res, err := tx.Exec(`INSERT INTO plans (title, from_key, created_at) VALUES (?, ?, ?)`, title, s.callerKey, now)
	if err != nil {
		return "", err
	}
	planID, _ := res.LastInsertId()
	ids := map[string]int64{}
	var b strings.Builder
	fmt.Fprintf(&b, "Plan #%d %q created.\n", planID, title)
	for i, it := range items {
		status := "pending"
		if len(it.DependsOn) > 0 {
			status = "blocked"
		}
		r, err := tx.Exec(`INSERT INTO tasks (from_key, from_name, to_project, body, status, created_at, plan_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			s.callerKey, s.callerName, targets[i].ID, it.Task, status, now, planID)
		if err != nil {
			return "", err
		}
		id, _ := r.LastInsertId()
		ids[it.Key] = id
		for _, d := range it.DependsOn {
			if _, err := tx.Exec(`INSERT INTO task_deps (task_id, dep_id) VALUES (?, ?)`, id, ids[d]); err != nil {
				return "", err
			}
		}
		fmt.Fprintf(&b, "- %s: task #%d for %s (%s)\n", it.Key, id, targets[i].Name, status)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	b.WriteString("Nothing runs until the user approves each task in the app; blocked tasks are released when their dependencies are done. Follow up with task_status.")
	return b.String(), nil
}

// settleDependents moves blocked tasks forward: to 'pending' once all their dependencies are
// done, or to 'cancelled' if any dependency failed, was rejected or was itself cancelled.
// Cancelling can unblock further cancellations, so it repeats until nothing changes.
func settleDependents() {
	for {
		changed := false
		for _, id := range blockedIDs() {
			var done, dead, total int
			rows, err := db.Query(`SELECT d.status FROM task_deps td JOIN tasks d ON d.id = td.dep_id WHERE td.task_id = ?`, id)
			if err != nil {
				return
			}
			for rows.Next() {
				var st string
				rows.Scan(&st)
				total++
				switch st {
				case "done":
					done++
				case "failed", "rejected", "cancelled":
					dead++
				}
			}
			rows.Close()
			next := ""
			if dead > 0 {
				next = "cancelled"
			} else if done == total {
				next = "pending"
			}
			if next == "" {
				continue
			}
			if _, err := db.Exec(`UPDATE tasks SET status = ? WHERE id = ? AND status = 'blocked'`, next, id); err == nil {
				changed = true
			}
		}
		if !changed {
			return
		}
	}
}

func blockedIDs() []int64 {
	var ids []int64
	rows, err := db.Query(`SELECT id FROM tasks WHERE status = 'blocked' ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

type planView struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	FromKey   string `json:"fromKey"` // "p<id>" of the project whose agent made the plan
	CreatedAt int64  `json:"createdAt"`
	Tasks     []task `json:"tasks"`
}

// listPlans returns the 20 newest plans with their tasks and dependencies. The pool has a single
// connection, so each result set is read fully and closed before the next query.
func listPlans() []planView {
	out := []planView{}
	rows, err := db.Query(`SELECT id, title, from_key, created_at FROM plans ORDER BY id DESC LIMIT 20`)
	if err != nil {
		return out
	}
	for rows.Next() {
		var p planView
		if rows.Scan(&p.ID, &p.Title, &p.FromKey, &p.CreatedAt) == nil {
			p.Tasks = []task{}
			out = append(out, p)
		}
	}
	rows.Close()
	for i := range out {
		trows, err := db.Query(`SELECT `+taskCols+` FROM tasks t JOIN projects p ON p.id = t.to_project WHERE t.plan_id = ? ORDER BY t.id`, out[i].ID)
		if err != nil {
			continue
		}
		for trows.Next() {
			if t, err := scanTask(trows); err == nil {
				out[i].Tasks = append(out[i].Tasks, t)
			}
		}
		trows.Close()
		for j := range out[i].Tasks {
			drows, err := db.Query(`SELECT dep_id FROM task_deps WHERE task_id = ? ORDER BY dep_id`, out[i].Tasks[j].ID)
			if err != nil {
				continue
			}
			for drows.Next() {
				var d int64
				if drows.Scan(&d) == nil {
					out[i].Tasks[j].DependsOn = append(out[i].Tasks[j].DependsOn, d)
				}
			}
			drows.Close()
		}
	}
	return out
}

func handleListPlans(w http.ResponseWriter, r *http.Request) { writeJSON(w, listPlans()) }
