package scheduler

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestUpgradedDatabaseAcceptsEveryTaskType(t *testing.T) {
	dir := t.TempDir()
	dbDir := filepath.Join(dir, ".flatrun")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", "file:"+filepath.Join(dbDir, "scheduler.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`
	CREATE TABLE scheduled_tasks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		type TEXT NOT NULL CHECK (type IN ('backup', 'command')),
		deployment_name TEXT NOT NULL,
		cron_expr TEXT NOT NULL,
		enabled BOOLEAN DEFAULT TRUE,
		config TEXT,
		last_run DATETIME,
		next_run DATETIME,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	INSERT INTO scheduled_tasks (name, type, deployment_name, cron_expr, config) VALUES ('nightly', 'backup', 'shop', '@daily', '{}');`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	m, err := NewManager(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := m.GetAllTasks()
	if err != nil || len(tasks) != 1 || tasks[0].Name != "nightly" {
		t.Fatalf("existing tasks = %+v, %v", tasks, err)
	}
	if err := m.SyncAgentTask("triage", "@hourly", "shop"); err != nil {
		t.Fatalf("agent task: %v", err)
	}
	if err := m.SyncRotationTask("deployment:shop", "TOKEN", "@weekly", "shop"); err != nil {
		t.Fatalf("rotation task: %v", err)
	}
	if _, err := m.CreateTask(&CreateTaskRequest{Name: "x", Type: "nonsense", DeploymentName: "shop", CronExpr: "@daily"}); err == nil {
		t.Fatal("an unknown task type was accepted")
	}
	if tasks, _ := m.GetAllTasks(); len(tasks) != 3 {
		t.Fatalf("tasks after upgrade = %d", len(tasks))
	}
}

func TestDueTasksIgnoreTheServerTimezone(t *testing.T) {
	for _, offset := range []int{3600, -5 * 3600} {
		local := time.Local
		time.Local = time.FixedZone("server", offset)
		t.Cleanup(func() { time.Local = local })

		m, err := NewManager(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		overdue, err := m.CreateTask(&CreateTaskRequest{Name: "overdue", Type: TaskTypeCommand, DeploymentName: "shop", CronExpr: "* * * * *", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		later, err := m.CreateTask(&CreateTaskRequest{Name: "later", Type: TaskTypeCommand, DeploymentName: "shop", CronExpr: "* * * * *", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := m.db.UpdateTaskRun(overdue.ID, now, now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := m.db.UpdateTaskRun(later.ID, now, now.Add(30*time.Minute)); err != nil {
			t.Fatal(err)
		}

		due, err := m.db.GetDueTasks()
		if err != nil {
			t.Fatal(err)
		}
		if len(due) != 1 || due[0].ID != overdue.ID {
			t.Fatalf("offset %ds: due tasks = %+v, want only the overdue one", offset, due)
		}
	}
}
