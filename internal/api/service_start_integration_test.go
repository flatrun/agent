package api

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/flatrun/agent/internal/credentials"
)

func TestStartingAServiceCreatesItsMissingContainer(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real containers")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skipf("docker daemon unreachable: %v", err)
	}

	s, tmpDir, ts := setupPlanTestServer(t)
	s.credentialsManager = credentials.NewManager(t.TempDir())
	name := fmt.Sprintf("flatrun-svcstart-%d", time.Now().UnixNano())
	dir := filepath.Join(tmpDir, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	spec := "name: " + name + `
services:
  web:
    image: alpine:latest
    command: ["sleep", "300"]
  worker:
    image: alpine:latest
    command: ["sleep", "300"]
`
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd := exec.Command("docker", "compose", "-p", name, "down", "--timeout", "1")
		cmd.Dir = dir
		_ = cmd.Run()
	})
	if out, err := s.manager.StartDeployment(name); err != nil {
		t.Fatalf("start failed: %v (%s)", err, out)
	}
	cmd := exec.Command("docker", "compose", "-p", name, "rm", "--stop", "--force", "worker")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("remove worker: %v, %s", err, out)
	}

	base := ts.URL + "/api/deployments/" + name
	resp, body := doJSON(t, http.MethodPost, base+"/services/worker/start", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST start = %d %v", resp.StatusCode, body)
	}
	resp, body = doJSON(t, http.MethodGet, base, nil)
	deployment, _ := body["deployment"].(map[string]any)
	if resp.StatusCode != http.StatusOK || deployment["status"] != "running" {
		t.Fatalf("GET deployment = %d %v, want running once worker is started", resp.StatusCode, body)
	}
}
