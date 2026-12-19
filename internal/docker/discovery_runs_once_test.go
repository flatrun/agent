package docker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseComposeServicesMarksOneShotAndProfiledServices(t *testing.T) {
	compose := `services:
  webservice-setup:
    image: ghcr.io/sourceant/webservice:929dece
    command: sh -c "php artisan workspace:setup"
    restart: "no"
  webservice-worker:
    image: ghcr.io/sourceant/webservice:929dece
    command: php artisan queue:work --tries=3 --sleep=3 --max-time=3600
    depends_on:
      webservice-setup:
        condition: service_completed_successfully
      memgraph:
        condition: service_healthy
    restart: unless-stopped
  memgraph:
    image: memgraph/memgraph:3.11.0
  debug:
    image: busybox
    profiles: ["debug"]
  web:
    image: nginx
    depends_on: [memgraph]
`
	dir := t.TempDir()
	path := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(path, []byte(compose), 0644); err != nil {
		t.Fatal(err)
	}

	services, err := NewDiscovery(dir).parseComposeServices(path)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, s := range services {
		byName[s.Name] = i
	}

	if !services[byName["webservice-setup"]].RunsOnce {
		t.Error("a service waited on with service_completed_successfully must be marked as running once")
	}
	for _, name := range []string{"webservice-worker", "memgraph", "web", "debug"} {
		if services[byName[name]].RunsOnce {
			t.Errorf("%s must not be marked as running once", name)
		}
	}
	if got := services[byName["webservice-worker"]].DependsOn; len(got) != 2 || got[0] != "memgraph" || got[1] != "webservice-setup" {
		t.Errorf("webservice-worker DependsOn = %v, want [memgraph webservice-setup]", got)
	}
	if got := services[byName["web"]].DependsOn; len(got) != 1 || got[0] != "memgraph" {
		t.Errorf("web DependsOn = %v, want [memgraph]", got)
	}
	if got := services[byName["debug"]].Profiles; len(got) != 1 || got[0] != "debug" {
		t.Errorf("debug Profiles = %v, want [debug]", got)
	}
}
