package api

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeploymentReportsAServiceThatIsDown(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real containers")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skipf("docker daemon unreachable: %v", err)
	}

	s, tmpDir, ts := setupPlanTestServer(t)
	name := fmt.Sprintf("flatrun-servicesdown-%d", time.Now().UnixNano())
	dir := filepath.Join(tmpDir, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	spec := "name: " + name + `
services:
  setup:
    image: alpine:latest
    command: ["true"]
  web:
    image: alpine:latest
    command: ["sleep", "300"]
  worker:
    image: alpine:latest
    command: ["sleep", "300"]
    depends_on:
      setup:
        condition: service_completed_successfully
`
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	compose := func(args ...string) {
		t.Helper()
		cmd := exec.Command("docker", append([]string{"compose", "-p", name}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compose %s: %v, %s", args[0], err, out)
		}
	}
	t.Cleanup(func() {
		cmd := exec.Command("docker", "compose", "-p", name, "down", "--timeout", "1")
		cmd.Dir = dir
		_ = cmd.Run()
	})
	if out, err := s.manager.StartDeployment(name); err != nil {
		t.Fatalf("start failed: %v (%s)", err, out)
	}

	base := ts.URL + "/api/deployments/" + name
	status := func() string {
		t.Helper()
		resp, body := doJSON(t, http.MethodGet, base, nil)
		deployment, _ := body["deployment"].(map[string]any)
		if resp.StatusCode != http.StatusOK || deployment == nil {
			t.Fatalf("GET deployment = %d %v", resp.StatusCode, body)
		}
		return deployment["status"].(string)
	}
	containerStep := func() map[string]any {
		t.Helper()
		resp, body := doJSON(t, http.MethodGet, base+"/diagnostics", nil)
		steps, _ := body["steps"].([]any)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET diagnostics = %d %v", resp.StatusCode, body)
		}
		for _, step := range steps {
			if step := step.(map[string]any); step["id"] == "container" {
				return step
			}
		}
		t.Fatalf("no container step in %v", body)
		return nil
	}

	if got := status(); got != "running" {
		t.Fatalf("status = %q, want running with setup exited after completing", got)
	}
	if step := containerStep(); step["status"] != "passed" {
		t.Fatalf("container step = %v, want passed", step)
	}

	compose("rm", "--stop", "--force", "worker")
	if got := status(); got != "degraded" {
		t.Fatalf("status = %q, want degraded once worker's container is gone", got)
	}
	step := containerStep()
	if step["status"] != "failed" || step["value"] != "worker" || !strings.Contains(step["detail"].(string), "worker has no running container") {
		t.Fatalf("container step = %v, want it to fail naming worker", step)
	}

	compose("run", "--detach", "--rm", "--no-deps", "worker", "sleep", "60")
	if got := status(); got != "degraded" {
		t.Fatalf("status = %q, want degraded while only a one-off job runs worker's image", got)
	}

	resp, body := doJSON(t, http.MethodPut, base+"/services/worker/settings", map[string]any{"allow_down": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings = %d %v", resp.StatusCode, body)
	}
	if got := status(); got != "running" {
		t.Fatalf("status = %q, want running once worker may be down", got)
	}
	if step := containerStep(); step["status"] != "passed" {
		t.Fatalf("container step = %v, want passed", step)
	}
}
