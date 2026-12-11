package docker

import (
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

func TestWorkerPoolDemand(t *testing.T) {
	slots := []string{"worker", "worker-2", "worker-3", "worker-4", "worker-5"}
	services := make(map[string]container.Summary)
	for _, name := range slots {
		services[name] = container.Summary{ID: name, State: container.StateExited}
	}
	services[slots[0]] = container.Summary{ID: slots[0], State: container.StateRunning}
	services[slots[2]] = container.Summary{ID: slots[2], State: container.StateRunning}
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		report, want string
		invalid      bool
	}{
		{`{"workers":5,"observed_at":1800000000}`, "worker-2", false},
		{`{"workers":2,"observed_at":1800000000}`, "", false},
		{`{"workers":5,"observed_at":1799999939}`, "", false},
		{`{"observed_at":1800000000}`, "", true},
	} {
		got, err := nextPoolWorker(services, slots, tc.report, now)
		if got != tc.want || (err != nil) != tc.invalid {
			t.Errorf("%s: got %q, %v", tc.report, got, err)
		}
	}
	services[slots[2]] = container.Summary{ID: slots[2], State: container.StatePaused}
	if got, err := nextPoolWorker(services, slots, `{"workers":2,"observed_at":1800000000}`, now); err != nil || got != "worker-2" {
		t.Fatalf("paused worker: %q, %v", got, err)
	}
	for i := range services {
		services[i] = container.Summary{ID: i, State: container.StateRunning}
	}
	got, err := nextPoolWorker(services, slots, `{"workers":12,"observed_at":1800000000}`, now)
	if got != "" || err != nil {
		t.Fatalf("full pool: %q, %v", got, err)
	}
}
