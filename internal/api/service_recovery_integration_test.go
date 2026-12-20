package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flatrun/agent/internal/credentials"
	"github.com/flatrun/agent/internal/notify"
)

func TestRecoveryStartsAServiceThatWentMissing(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real containers")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skipf("docker daemon unreachable: %v", err)
	}

	s, tmpDir, ts := setupPlanTestServer(t)
	s.notify = notify.NewService(tmpDir)
	t.Cleanup(func() { _ = s.notify.Close() })
	s.jobs = newJobRegistry()
	s.recovery = newServiceRecovery()
	s.stopped = newStoppedServices(tmpDir)
	s.credentialsManager = credentials.NewManager(t.TempDir())

	var mu sync.Mutex
	var delivered []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		delivered = append(delivered, string(body))
		mu.Unlock()
	}))
	t.Cleanup(hook.Close)
	received := func(text string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, body := range delivered {
			if strings.Contains(body, text) {
				return true
			}
		}
		return false
	}

	resp, body := doJSON(t, http.MethodPut, ts.URL+"/api/notifications/targets", map[string]any{
		"targets": []map[string]any{{
			"id": "ops", "name": "Ops", "enabled": true,
			"url": "generic+" + hook.URL + "/hook",
		}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT targets = %d %v", resp.StatusCode, body)
	}

	name := fmt.Sprintf("flatrun-recovery-%d", time.Now().UnixNano())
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
	incident := func(key string) map[string]any {
		t.Helper()
		resp, body := doJSON(t, http.MethodGet, ts.URL+"/api/notifications/incidents", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET incidents = %d %v", resp.StatusCode, body)
		}
		list, _ := body["incidents"].([]any)
		for _, item := range list {
			if item := item.(map[string]any); item["correlation_key"] == key {
				return item
			}
		}
		return nil
	}

	cmd := exec.Command("docker", "compose", "-p", name, "rm", "--stop", "--force", "worker")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("remove worker: %v, %s", err, out)
	}
	if got := status(); got != "degraded" {
		t.Fatalf("status = %q, want degraded once worker's container is gone", got)
	}

	now := time.Now()
	s.checkNeededServices(now)
	if incident(servicesDownCorrelation(name)) != nil {
		t.Fatal("alerted before the grace period passed")
	}
	if got := status(); got != "degraded" {
		t.Fatalf("status = %q, want worker left alone during the grace period", got)
	}

	s.checkNeededServices(now.Add(recoveryGrace))
	open := incident(servicesDownCorrelation(name))
	if open == nil || open["status"] != "open" {
		t.Fatalf("incident = %v, want an open alert for the missing worker", open)
	}
	if !received("is missing a service") || !received("worker has no running container") {
		t.Fatalf("webhook got %v, want the missing worker reported", delivered)
	}
	if got := status(); got != "running" {
		t.Fatalf("status = %q, want worker started again", got)
	}

	s.checkNeededServices(now.Add(recoveryGrace + time.Second))
	if resolved := incident(servicesDownCorrelation(name)); resolved["status"] != "resolved" {
		t.Fatalf("incident = %v, want it resolved once worker runs", resolved)
	}

	resp, body = doJSON(t, http.MethodPost, base+"/services/worker/stop", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST stop = %d %v", resp.StatusCode, body)
	}
	later := now.Add(time.Hour)
	s.checkNeededServices(later)
	s.checkNeededServices(later.Add(recoveryGrace))
	if got := status(); got != "degraded" {
		t.Fatalf("status = %q, want worker left stopped after an operator stopped it", got)
	}
	if !newStoppedServices(tmpDir).has(name, "worker") {
		t.Fatal("the operator's stop was not kept for after an agent restart")
	}

	resp, body = doJSON(t, http.MethodPost, base+"/services/worker/start", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST start = %d %v", resp.StatusCode, body)
	}
	if newStoppedServices(tmpDir).has(name, "worker") {
		t.Fatal("starting worker did not clear the operator's stop")
	}
}

func TestRecoveryGivesUpOnAServiceThatWillNotStart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real containers")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skipf("docker daemon unreachable: %v", err)
	}

	s, tmpDir, ts := setupPlanTestServer(t)
	s.notify = notify.NewService(tmpDir)
	t.Cleanup(func() { _ = s.notify.Close() })
	s.jobs = newJobRegistry()
	s.recovery = newServiceRecovery()
	s.stopped = newStoppedServices(tmpDir)
	s.credentialsManager = credentials.NewManager(t.TempDir())

	name := fmt.Sprintf("flatrun-giveup-%d", time.Now().UnixNano())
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
    command: ["false"]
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

	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, body := doJSON(t, http.MethodGet, ts.URL+"/api/deployments/"+name, nil)
		deployment, _ := body["deployment"].(map[string]any)
		if resp.StatusCode == http.StatusOK && deployment["status"] == "degraded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deployment never reported worker down: %v", body)
		}
		time.Sleep(200 * time.Millisecond)
	}

	now := time.Now()
	s.checkNeededServices(now)
	for i := 0; i <= maxRecoveryAttempts; i++ {
		now = now.Add(recoveryGrace + recoveryCooldown)
		s.checkNeededServices(now)
		time.Sleep(time.Second)
	}

	resp, body := doJSON(t, http.MethodGet, ts.URL+"/api/notifications/incidents", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET incidents = %d %v", resp.StatusCode, body)
	}
	var gaveUp map[string]any
	for _, item := range body["incidents"].([]any) {
		if item := item.(map[string]any); item["correlation_key"] == recoveryCorrelation(recoveryKey(name, "worker")) {
			gaveUp = item
		}
	}
	if gaveUp == nil || gaveUp["status"] != "open" || gaveUp["severity"] != "critical" {
		t.Fatalf("incident = %v, want an open critical alert that recovery gave up", gaveUp)
	}
	if attempts := s.recovery.attempts[recoveryKey(name, "worker")]; attempts != maxRecoveryAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, maxRecoveryAttempts)
	}
}
