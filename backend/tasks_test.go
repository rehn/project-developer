package main

import (
	"strconv"
	"strings"
	"testing"
)

func testDB(t *testing.T) (a, b project) {
	t.Helper()
	t.Setenv("DATA_DIR", t.TempDir())
	if err := initDB(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"api", "web"} {
		if _, err := db.Exec(`INSERT INTO projects (name, repo_url, dir, created_at) VALUES (?, 'x', ?, 0)`, n, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	return *findProject("api"), *findProject("web")
}

func sess(p project) *askSess {
	return &askSess{callerKey: "p" + itoa(p.ID), callerName: p.Name, limit: 10}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func approve(t *testing.T, id int64) {
	t.Helper()
	if _, err := db.Exec(`UPDATE tasks SET status='approved' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
}

func TestTaskLifecycle(t *testing.T) {
	api, web := testDB(t)
	id, err := createTask(sess(web).callerKey, "web", api, "add endpoint")
	if err != nil {
		t.Fatal(err)
	}

	// Not approved yet: nothing to report.
	if _, err := reportResult(sess(api), id, "done", "x", ""); err == nil {
		t.Fatal("report on a pending task should fail")
	}
	approve(t, id)

	// Only the receiving project may report.
	if _, err := reportResult(sess(web), id, "done", "x", ""); err == nil {
		t.Fatal("requester must not be able to report")
	}
	if _, err := reportResult(sess(api), id, "maybe", "x", ""); err == nil {
		t.Fatal("bad status should fail")
	}
	if _, err := reportResult(sess(api), id, "done", "added /v1/foo", "https://example/pr/1"); err != nil {
		t.Fatal(err)
	}
	// Second report is refused.
	if _, err := reportResult(sess(api), id, "failed", "again", ""); err == nil {
		t.Fatal("double report should fail")
	}

	out, err := taskStatus(sess(web), id)
	if err != nil || !strings.Contains(out, "done") || !strings.Contains(out, "added /v1/foo") || !strings.Contains(out, "pr/1") {
		t.Fatalf("status: %q %v", out, err)
	}
	// The receiver didn't request it, so it can't see it.
	if out, _ := taskStatus(sess(api), id); !strings.Contains(out, "No matching") {
		t.Fatalf("receiver should not see it: %q", out)
	}
	if got := recentTasks(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("recent: %+v", got)
	}
}

func TestFinishFromUI(t *testing.T) {
	api, web := testDB(t)
	id, _ := createTask("p"+itoa(web.ID), "web", api, "x")
	if err := finishTask(id, 0, "failed", "gave up", ""); err == nil {
		t.Fatal("pending task can't be finished")
	}
	approve(t, id)
	if err := finishTask(id, 0, "failed", "gave up", ""); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationOnOldSchema(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	if err := initDB(); err != nil {
		t.Fatal(err)
	}
	// Simulate a database from before the result columns existed.
	db.Exec(`DROP TABLE tasks`)
	db.Exec(`CREATE TABLE tasks (id INTEGER PRIMARY KEY, from_name TEXT NOT NULL, to_project INTEGER NOT NULL, body TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', created_at INTEGER NOT NULL)`)
	db.Close()
	if err := initDB(); err != nil { // second start must add the columns and not fail
		t.Fatal(err)
	}
	if _, err := db.Exec(`SELECT from_key, result, pr_url, finished_at FROM tasks`); err != nil {
		t.Fatal(err)
	}
}

func TestPlanDependencies(t *testing.T) {
	api, web := testDB(t)
	db.Exec(`INSERT INTO projects (name, repo_url, dir, created_at) VALUES ('orc', 'x', ?, 0)`, t.TempDir())
	orc := sess(*findProject("orc"))
	statusOf := func(id int64) string {
		var st string
		db.QueryRow(`SELECT status FROM tasks WHERE id=?`, id).Scan(&st)
		return st
	}
	mk := func() (int64, int64, int64) {
		items := []planTask{
			{Key: "a", Project: "api", Task: "add endpoint"},
			{Key: "w", Project: "web", Task: "use endpoint", DependsOn: []string{"a"}},
			{Key: "w2", Project: "web", Task: "polish", DependsOn: []string{"w"}},
		}
		if _, err := createPlan(orc, "t", items); err != nil {
			t.Fatal(err)
		}
		var ids []int64
		rows, _ := db.Query(`SELECT id FROM tasks ORDER BY id DESC LIMIT 3`)
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			ids = append([]int64{id}, ids...)
		}
		rows.Close()
		return ids[0], ids[1], ids[2]
	}

	a, w, w2 := mk()
	if statusOf(a) != "pending" || statusOf(w) != "blocked" || statusOf(w2) != "blocked" {
		t.Fatal("initial states wrong")
	}
	approve(t, a)
	if err := finishTask(a, api.ID, "done", "ok", ""); err != nil {
		t.Fatal(err)
	}
	if statusOf(w) != "pending" || statusOf(w2) != "blocked" {
		t.Fatalf("after a done: %s %s", statusOf(w), statusOf(w2))
	}
	approve(t, w)
	finishTask(w, web.ID, "failed", "nope", "")
	if statusOf(w2) != "cancelled" {
		t.Fatalf("dependent of failed task should be cancelled, got %s", statusOf(w2))
	}

	// Rejecting the root cancels the whole chain.
	a, w, w2 = mk()
	db.Exec(`UPDATE tasks SET status='rejected' WHERE id=?`, a)
	settleDependents()
	if statusOf(w) != "cancelled" || statusOf(w2) != "cancelled" {
		t.Fatalf("reject should cascade: %s %s", statusOf(w), statusOf(w2))
	}
}

func TestPlanValidation(t *testing.T) {
	_, web := testDB(t)
	s := sess(web)
	bad := map[string][]planTask{
		"forward dep": {{Key: "a", Project: "api", Task: "x", DependsOn: []string{"b"}}, {Key: "b", Project: "api", Task: "x"}},
		"dup key":     {{Key: "a", Project: "api", Task: "x"}, {Key: "a", Project: "api", Task: "y"}},
		"own project": {{Key: "a", Project: "web", Task: "x"}},
		"no project":  {{Key: "a", Project: "nope", Task: "x"}},
		"empty":       {},
	}
	for name, items := range bad {
		if _, err := createPlan(s, "t", items); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM tasks`).Scan(&n)
	if n != 0 || s.tasks != 0 {
		t.Fatalf("failed plans must not create tasks or use the limit (tasks=%d, used=%d)", n, s.tasks)
	}
}

func TestOrchestratorFlag(t *testing.T) {
	api, _ := testDB(t)
	if len(orchestratorArgs(api)) != 0 {
		t.Fatal("a normal project must not get the orchestrator prompt")
	}
	setSetting(orchestratorKey(api.ID), "1")
	p, err := getProject(strconv.FormatInt(api.ID, 10))
	if err != nil || !p.Orchestrator {
		t.Fatalf("flag not read back: %+v %v", p, err)
	}
	args := orchestratorArgs(p)
	if len(args) != 2 || args[0] != "--append-system-prompt" || !strings.Contains(args[1], "create_plan") {
		t.Fatalf("unexpected args: %v", args)
	}
	deleteSetting(orchestratorKey(api.ID))
	if p, _ := getProject(strconv.FormatInt(api.ID, 10)); p.Orchestrator {
		t.Fatal("flag should be cleared")
	}
}

func TestListPlans(t *testing.T) {
	testDB(t)
	db.Exec(`INSERT INTO projects (name, repo_url, dir, created_at) VALUES ('orc', 'x', ?, 0)`, t.TempDir())
	orc := sess(*findProject("orc"))
	if _, err := createPlan(orc, "ship it", []planTask{
		{Key: "a", Project: "api", Task: "x"},
		{Key: "w", Project: "web", Task: "y", DependsOn: []string{"a"}},
	}); err != nil {
		t.Fatal(err)
	}
	ps := listPlans()
	if len(ps) != 1 || ps[0].Title != "ship it" || ps[0].FromKey != orc.callerKey || len(ps[0].Tasks) != 2 {
		t.Fatalf("plans: %+v", ps)
	}
	if got := ps[0].Tasks[1].DependsOn; len(got) != 1 || got[0] != ps[0].Tasks[0].ID {
		t.Fatalf("deps: %v", got)
	}
}
