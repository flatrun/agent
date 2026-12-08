package docker

import (
	"context"
	"fmt"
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
	started, err := manager.WakePoolWorker(context.Background(), name, slots)
	if err != nil || !started {
		t.Fatalf("wake: %t, %v", started, err)
	}
	if got := compose("ps", "--status", "running", "--services"); !strings.Contains(got, "extra") || strings.Contains(got, "reserve") {
		t.Fatalf("running services: %s", got)
	}
	started, err = manager.WakePoolWorker(context.Background(), name, slots)
	if err != nil || started {
		t.Fatalf("repeat: %t, %v", started, err)
	}
}
