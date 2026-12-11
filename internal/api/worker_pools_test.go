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

	"github.com/flatrun/agent/internal/auth"
	"github.com/flatrun/agent/internal/docker"
	"github.com/flatrun/agent/internal/proxy"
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

func TestManagedWorkersDrainAndWakeAgain(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("FLATRUN_TEST_WORKER_POOL") != "1" {
		t.Skip("requires Linux, Docker and python:3.12-slim")
	}
	s, root, ts := setupPlanTestServer(t)
	name := fmt.Sprintf("pool-lifecycle-%d", time.Now().UnixNano())
	createTestDeployment(t, root, name, &models.ServiceMetadata{Name: name})
	url := ts.URL + "/api/deployments/" + name
	spec := "name: " + name + `
services:
  api:
    image: python:3.12-slim
    command: [sleep, '300']
    volumes: [queue:/queue]
  broker:
    image: redis:7-alpine
    profiles: [broker]
  worker:
    image: python:3.12-slim
    command: [python, /queue/worker.py]
    profiles: [workers]
    volumes: [queue:/queue]
volumes:
  queue: {}
`
	resp, b := doJSON(t, http.MethodPut, url, map[string]any{"compose_content": spec})
	if resp.StatusCode != 200 {
		t.Fatalf("compose: %v", b)
	}
	compose := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
		cmd.Dir = filepath.Join(root, name)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("compose %s: %v %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { compose("--profile", "*", "down", "--remove-orphans", "-v", "--timeout", "1") })
	compose("up", "-d", "--pull", "never")
	py := func(code string, args ...string) string {
		t.Helper()
		return compose(append([]string{"exec", "-T", "api", "python", "-c", code}, args...)...)
	}
	py("from pathlib import Path;import sys;Path('/queue/worker.py').write_text(sys.argv[1])", `import os, signal, time
from pathlib import Path
q = Path("/queue")
stopping = False
def drain(*args):
    global stopping
    stopping = True
signal.signal(signal.SIGTERM, drain)
while not stopping:
    for job in sorted(q.glob("ready-*")):
        active = q / job.name.replace("ready-", "active-")
        try:
            job.rename(active)
        except FileNotFoundError:
            continue
        with (q / "effects").open("a") as log:
            log.write("start " + active.name + "\n")
        while not (q / "release").exists():
            time.sleep(.05)
        with (q / "effects").open("a") as log:
            log.write("finish " + active.name + "\n")
        active.unlink()
        break
    time.sleep(.05)
`)
	config := models.WorkerPool{Type: "file", Service: "worker", ProbeService: "api", Max: 3, IdleSeconds: 1, WorkerMemoryBytes: 1 << 20, DrainOnTerm: true}
	put := func() {
		t.Helper()
		resp, b := doJSON(t, http.MethodPut, url+"/metadata", map[string]any{"worker_pools": []models.WorkerPool{config}})
		if resp.StatusCode != 200 {
			t.Fatalf("pool: %d %v", resp.StatusCode, b)
		}
	}
	put()
	report := func(n int) {
		py("import time,json,sys;from pathlib import Path;Path('/tmp/worker-demand.json').write_text(json.dumps(dict(workers=int(sys.argv[1]),observed_at=int(time.time()))))", fmt.Sprint(n))
	}
	count := func() int {
		cmd := exec.Command("docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+name, "--filter", "label=io.flatrun.worker.slot")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return len(strings.Fields(string(out)))
	}
	tick := func() {
		t.Helper()
		s.checkWorkerPools(context.Background(), s.wakePoolWorker)
		if n := count(); n > 3 {
			t.Fatalf("exceeded max: %d", n)
		}
	}
	until := func(want int) {
		t.Helper()
		for end := time.Now().Add(16 * time.Second); time.Now().Before(end); {
			tick()
			if count() == want {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("worker count %d, want %d", count(), want)
	}
	enqueue := func(n int) {
		py("from pathlib import Path;import sys;[(Path('/queue')/('ready-'+str(i))).touch() for i in range(int(sys.argv[1]))]", fmt.Sprint(n))
	}
	report(0)
	tick()
	if count() != 0 {
		t.Fatal("expected zero workers")
	}
	enqueue(5)
	report(5)
	until(3)
	ids, err := exec.Command("docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+name, "--filter", "label=io.flatrun.worker.slot=1").Output()
	if err != nil {
		t.Fatal(err)
	}
	pausedID := strings.TrimSpace(string(ids))
	if err := exec.Command("docker", "pause", pausedID).Run(); err != nil {
		t.Fatal(err)
	}
	tick()
	state, err := exec.Command("docker", "inspect", "--format", "{{.State.Status}}", pausedID).Output()
	if err != nil || strings.TrimSpace(string(state)) != "running" || count() != 3 {
		t.Fatalf("paused pool slot: %s %v", state, err)
	}
	// Recreate the controller while the containers still own their jobs.
	s = &Server{manager: docker.NewManager(root), config: s.config}
	report(5)
	tick()
	for end := time.Now().Add(5 * time.Second); py("from pathlib import Path;print(len(list(Path('/queue').glob('active-*'))))") != "3"; {
		if time.Now().After(end) {
			t.Fatal("workers did not claim jobs")
		}
	}
	config.Max = 0
	put()
	tick()
	time.Sleep(1200 * time.Millisecond)
	tick()
	if count() != 3 {
		t.Fatal("graceful drain interrupted an active job")
	}
	py("from pathlib import Path;Path('/queue/release').touch()")
	until(0)
	config.Max = 3
	put()
	enqueue(1)
	report(1)
	until(1)
	for end := time.Now().Add(5 * time.Second); ; {
		if py("from pathlib import Path;print(len(list(Path('/queue').glob('ready-*')))+len(list(Path('/queue').glob('active-*'))))") == "0" {
			break
		}
		if time.Now().After(end) {
			t.Fatal("worker did not finish remaining jobs")
		}
	}
	report(0)
	until(0)
	config.Min = 1
	put()
	report(0)
	until(1)
	py("from pathlib import Path;Path('/tmp/worker-demand.json').write_text('{\"workers\":3,\"observed_at\":1}')")
	tick()
	if count() != 1 {
		t.Fatal("stale demand changed the pool")
	}
	resp, b = doJSON(t, http.MethodPut, url+"/metadata", map[string]any{"worker_pools": []models.WorkerPool{}})
	if resp.StatusCode != 200 {
		t.Fatalf("remove pool: %v", b)
	}
	until(0)
	compose("up", "-d", "--pull", "never", "broker")
	config.Type = "redis-lists"
	config.ProbeService = "broker"
	config.ReadyList = "ready"
	config.ProcessingList = "processing"
	config.JobsPerWorker = 2
	config.Min = 0
	config.Max = 3
	put()
	compose("exec", "-T", "broker", "redis-cli", "RPUSH", "ready", "a", "b")
	compose("exec", "-T", "broker", "redis-cli", "RPUSH", "processing", "c")
	until(2)
	compose("exec", "-T", "broker", "redis-cli", "DEL", "ready", "processing")
	until(0)
	events := py("from pathlib import Path;print(Path('/queue/effects').read_text())")
	for i := 0; i < 5; i++ {
		want := 1
		if i == 0 {
			want = 2
		}
		for _, action := range []string{"start", "finish"} {
			if strings.Count(events, fmt.Sprintf("%s active-%d", action, i)) != want {
				t.Fatalf("unexpected effects: %s", events)
			}
		}
	}
}

func TestWorkerPoolConfigurationRequiresProjectAdmin(t *testing.T) {
	s, router, cleanup := setupObjectStoreTestServer(t)
	defer cleanup()
	s.manager = docker.NewManager(s.config.DeploymentsPath)
	s.proxyOrchestrator = proxy.NewOrchestrator(s.config)
	for _, name := range []string{"shop", "other"} {
		createTestDeployment(t, s.config.DeploymentsPath, name, &models.ServiceMetadata{Name: name})
	}
	mw := s.authMiddleware
	router.PUT("/api/deployments/:name/metadata", mw.RequireAuth(), mw.RequirePermission(auth.PermDeploymentsWrite), mw.RequireDeploymentAccess(auth.AccessLevelWrite), s.updateDeploymentMetadata)
	for _, tc := range []struct {
		name, level, project string
		want                 int
	}{{"pool-shop-admin", auth.AccessLevelAdmin, "shop", 200}, {"pool-shop-writer", auth.AccessLevelWrite, "shop", 403}, {"pool-other-admin", auth.AccessLevelAdmin, "other", 403}} {
		token := objectStoreKey(t, s, tc.name, []string{auth.PermDeploymentsWrite.String()}, auth.DeploymentAccess{tc.project: tc.level})
		w := osReq(t, router, http.MethodPut, "/api/deployments/shop/metadata", token, map[string]any{"worker_pools": []models.WorkerPool{}})
		if w.Code != tc.want {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body.String())
		}
	}
}
