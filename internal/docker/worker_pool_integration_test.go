package docker

import (
	"context"
	"fmt"
	"github.com/flatrun/agent/pkg/models"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWakePoolWorkerWithCompose(t *testing.T) {
	if os.Getenv("FLATRUN_TEST_WORKER_POOL") != "1" {
		t.Skip("requires a local Docker engine and python:3.12-slim")
	}
	root := t.TempDir()
	name := fmt.Sprintf("worker-pool-%d", time.Now().UnixNano())
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	spec := fmt.Sprintf(`name: %s
services:
  warm: &worker
    image: python:3.12-slim
    command: [sleep, '300']
  extra:
    <<: *worker
    profiles: [burst]
  reserve:
    <<: *worker
    profiles: [burst]
`, name)
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	compose := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("compose %s: %v, %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { compose("--profile", "burst", "down", "--timeout", "1") })
	compose("up", "-d", "--pull", "never")
	if got := compose("ps", "--all", "--services"); got != "warm" {
		t.Fatalf("initial services: %s", got)
	}
	compose("exec", "-T", "warm", "python", "-c", `import json,time; open("/tmp/worker-demand.json","w").write(json.dumps({"workers":2,"observed_at":int(time.time())}))`)
	manager := NewManager(root)
	slots := []string{"warm", "extra", "reserve"}
	pool := models.WorkerPool{Services: slots, WorkerMemoryBytes: 1 << 30}
	if err := manager.SaveMetadata(name, &models.ServiceMetadata{Name: name, WorkerPools: []models.WorkerPool{pool}}); err != nil {
		t.Fatal(err)
	}
	wake := func(available uint64) (bool, error) {
		return manager.WakePoolWorker(context.Background(), name, pool, available)
	}
	if started, err := wake(pool.WorkerMemoryBytes); err != nil || started {
		t.Fatalf("warm worker peak was not reserved: %v %v", started, err)
	}
	started, err := wake(4 << 30)
	if err != nil || !started {
		t.Fatalf("wake: %t, %v", started, err)
	}
	if got := compose("ps", "--status", "running", "--services"); !strings.Contains(got, "extra") || strings.Contains(got, "reserve") {
		t.Fatalf("running services: %s", got)
	}
	started, err = wake(4 << 30)
	if err != nil || started {
		t.Fatalf("repeat: %t, %v", started, err)
	}
	compose("exec", "-T", "warm", "python", "-c", `import json,time; open("/tmp/worker-demand.json","w").write(json.dumps({"workers":3,"observed_at":int(time.time())}))`)
	if started, err := wake(4 << 30); err != nil || !started {
		t.Fatalf("fill last slot: %v %v", started, err)
	}
	compose("pause", "extra")
	id := compose("ps", "--all", "-q", "extra")
	if started, err := wake(4 << 30); err != nil || !started {
		t.Fatalf("resume: %v %v", started, err)
	}
	if got := compose("ps", "--status", "running", "-q", "extra"); got != id || id == "" {
		t.Fatalf("expected original container %s running, got %s", id, got)
	}
}
