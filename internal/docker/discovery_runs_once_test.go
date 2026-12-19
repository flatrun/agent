package docker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flatrun/agent/pkg/models"
)

const runsOnceCompose = `services:
  setup:
    image: example/api:1.0
    command: sh -c "php artisan setup"
    restart: "no"
  queue:
    image: example/api:1.0
    command: php artisan queue:work
    depends_on:
      setup:
        condition: service_completed_successfully
      graph:
        condition: service_healthy
    restart: unless-stopped
  graph:
    image: memgraph/memgraph:3.11.0
  debug:
    image: busybox
    profiles: ["debug"]
  web:
    image: nginx
    depends_on: [graph]
`

func parseServicesIn(t *testing.T, dir string) map[string]models.Service {
	t.Helper()
	path := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(path, []byte(runsOnceCompose), 0644); err != nil {
		t.Fatal(err)
	}
	services, err := NewDiscovery(dir).parseComposeServices(path)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]models.Service{}
	for _, s := range services {
		byName[s.Name] = s
	}
	return byName
}

func unsetComposeProfiles(t *testing.T) {
	t.Helper()
	previous, had := os.LookupEnv("COMPOSE_PROFILES")
	os.Unsetenv("COMPOSE_PROFILES")
	t.Cleanup(func() {
		if had {
			os.Setenv("COMPOSE_PROFILES", previous)
		}
	})
}

func TestParseComposeServicesMarksOneShotServices(t *testing.T) {
	unsetComposeProfiles(t)
	services := parseServicesIn(t, t.TempDir())

	if !services["setup"].RunsOnce {
		t.Error("a service waited on with service_completed_successfully must be marked as running once")
	}
	for _, name := range []string{"queue", "graph", "web", "debug"} {
		if services[name].RunsOnce {
			t.Errorf("%s must not be marked as running once", name)
		}
	}
	if got := services["queue"].DependsOn; len(got) != 2 || got[0] != "graph" || got[1] != "setup" {
		t.Errorf("queue DependsOn = %v, want [graph setup]", got)
	}
	if got := services["web"].DependsOn; len(got) != 1 || got[0] != "graph" {
		t.Errorf("web DependsOn = %v, want [graph]", got)
	}
}

// Each case matches what `docker compose config --services` (v5.3.0) lists:
// compose reads COMPOSE_PROFILES from its own environment first, from the
// --env-file the agent passes when .env.flatrun exists, and otherwise from .env.
func TestParseComposeServicesMarksProfilesThatAreOff(t *testing.T) {
	tests := []struct {
		name         string
		env          *string
		dotEnv       string
		flatrunEnv   *string
		wantInactive bool
	}{
		{name: "no profile enabled", wantInactive: true},
		{name: "enabled in .env", dotEnv: "COMPOSE_PROFILES=debug\n", wantInactive: false},
		{name: "quoted in .env", dotEnv: "COMPOSE_PROFILES=\"other,debug\"\n", wantInactive: false},
		{name: "every profile", dotEnv: "COMPOSE_PROFILES=*\n", wantInactive: false},
		{name: ".env.flatrun hides .env", dotEnv: "COMPOSE_PROFILES=debug\n", flatrunEnv: ptr("OTHER=1\n"), wantInactive: true},
		{name: "enabled in .env.flatrun", flatrunEnv: ptr("COMPOSE_PROFILES=debug\n"), wantInactive: false},
		{name: "agent environment wins", env: ptr(""), dotEnv: "COMPOSE_PROFILES=debug\n", wantInactive: true},
		{name: "enabled in agent environment", env: ptr("debug"), wantInactive: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != nil {
				t.Setenv("COMPOSE_PROFILES", *tt.env)
			} else {
				unsetComposeProfiles(t)
			}
			dir := t.TempDir()
			if tt.dotEnv != "" {
				if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(tt.dotEnv), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.flatrunEnv != nil {
				if err := os.WriteFile(filepath.Join(dir, ".env.flatrun"), []byte(*tt.flatrunEnv), 0644); err != nil {
					t.Fatal(err)
				}
			}
			services := parseServicesIn(t, dir)
			if got := services["debug"].Inactive; got != tt.wantInactive {
				t.Errorf("debug Inactive = %v, want %v", got, tt.wantInactive)
			}
			if services["web"].Inactive {
				t.Error("a service without profiles is always started")
			}
		})
	}
}

func ptr(s string) *string { return &s }
