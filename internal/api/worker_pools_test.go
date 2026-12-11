package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flatrun/agent/pkg/models"
)

func TestWorkerPoolsFollowDeploymentMetadata(t *testing.T) {
	s, root, ts := setupPlanTestServer(t)
	createTestDeployment(t, root, "shop", &models.ServiceMetadata{Name: "shop"})
	url := ts.URL + "/api/deployments/shop"
	resp, body := doJSON(t, http.MethodPut, url, map[string]any{"compose_content": "services:\n  warm:\n    image: busybox\n  extra:\n    image: busybox\n"})
	if resp.StatusCode != 200 {
		t.Fatalf("compose: %d %v", resp.StatusCode, body)
	}
	check := func(want ...string) {
		t.Helper()
		var got []string
		s.checkWorkerPools(context.Background(), func(_ context.Context, name string, p models.WorkerPool) (bool, error) {
			if name != "shop" || p.WorkerMemoryBytes != 1024 {
				t.Fatalf("unexpected pool: %s %+v", name, p)
			}
			got = append(got, p.Services...)
			return false, nil
		})
		if !slices.Equal(got, want) {
			t.Fatalf("scheduler saw %v, want %v", got, want)
		}
	}
	put := func(status int, data map[string]any) {
		t.Helper()
		resp, body := doJSON(t, http.MethodPut, url+"/metadata", data)
		if resp.StatusCode != status {
			t.Fatalf("metadata: %d %v; want %d", resp.StatusCode, body, status)
		}
	}
	pool := func(names ...string) map[string]any {
		return map[string]any{"worker_pools": []models.WorkerPool{{Services: names, WorkerMemoryBytes: 1024}}}
	}
	check()
	put(200, pool("warm", "extra"))
	check("warm", "extra")
	put(400, pool("warm", "other-project"))
	put(400, pool("warm", "warm"))
	put(200, map[string]any{"name": "shop"})
	check("warm", "extra")
	put(200, pool("extra", "warm"))
	check("extra", "warm")
	put(200, map[string]any{"worker_pools": []models.WorkerPool{}})
	check()
}

func TestRunningAgentPicksUpNewWorkerPool(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("FLATRUN_TEST_WORKER_POOL") != "1" {
		t.Skip("requires a Linux agent, Docker and python:3.12-slim")
	}
	s, root, ts := setupPlanTestServer(t)
	name := fmt.Sprintf("pool-reload-%d", time.Now().UnixNano())
	createTestDeployment(t, root, name, &models.ServiceMetadata{Name: name})
	url := ts.URL + "/api/deployments/" + name
	spec := "services:\n  warm: &worker\n    image: python:3.12-slim\n    command: [sleep, '300']\n  extra:\n    <<: *worker\n    profiles: [burst]\n"
	resp, b := doJSON(t, http.MethodPut, url, map[string]any{"compose_content": spec})
	if resp.StatusCode != 200 {
		t.Fatalf("compose: %d %v", resp.StatusCode, b)
	}
	compose := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
		cmd.Dir = filepath.Join(root, name)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("compose %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { compose("--profile", "burst", "down", "--timeout", "1") })
	compose("up", "-d", "--pull", "never")
	if got := compose("ps", "--services"); got != "warm" {
		t.Fatalf("initial services: %s", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.runWorkerPools(ctx) }()
	defer func() { cancel(); <-done }()
	compose("exec", "-T", "warm", "python", "-c", `import json,time; open("/tmp/worker-demand.json","w").write(json.dumps({"workers":2,"observed_at":int(time.time())}))`)
	resp, b = doJSON(t, http.MethodPut, url+"/metadata", map[string]any{"worker_pools": []models.WorkerPool{{Services: []string{"warm", "extra"}, WorkerMemoryBytes: 1024}}})
	if resp.StatusCode != 200 {
		t.Fatalf("metadata: %d %v", resp.StatusCode, b)
	}
	for limit := time.Now().Add(40 * time.Second); time.Now().Before(limit); {
		if slices.Contains(strings.Fields(compose("ps", "--status", "running", "--services")), "extra") {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("running agent did not start the extra worker")
}
