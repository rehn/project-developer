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
