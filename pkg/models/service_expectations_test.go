package models

import (
	"reflect"
	"testing"
)

func TestServiceRequired(t *testing.T) {
	meta := &ServiceMetadata{
		ServiceSettings: map[string]ServiceSettings{"reports": {AllowDown: true}},
		ServiceSleep: map[string]SleepConfig{
			"preview": {Enabled: true, Sleeping: true},
			"docs":    {Enabled: true},
		},
		WorkerPools: []WorkerPool{
			{Services: []string{"worker", "worker-2", "worker-3"}},
			{Type: "sourceant", Service: "delivery", ProbeService: "app"},
			{Type: "sourceant", Service: "upkeep", ProbeService: "app", Min: 1},
		},
	}
	d := &Deployment{Metadata: meta}

	tests := []struct {
		service Service
		want    bool
	}{
		{Service{Name: "app", Replicas: 1}, true},
		{Service{Name: "migrate", Replicas: 1, RunsOnce: true}, false},
		{Service{Name: "debug", Replicas: 1, Profiles: []string{"debug"}, Inactive: true}, false},
		{Service{Name: "tools", Replicas: 1, Profiles: []string{"tools"}}, true},
		{Service{Name: "spare", Replicas: 0}, false},
		{Service{Name: "api", Replicas: 1, HandedOff: true}, false},
		{Service{Name: "reports", Replicas: 1}, false},
		{Service{Name: "preview", Replicas: 1}, false},
		// Sleep is on but the service is awake, so it must be running.
		{Service{Name: "docs", Replicas: 1}, true},
		{Service{Name: "worker", Replicas: 1}, true},
		{Service{Name: "worker-2", Replicas: 1}, false},
		{Service{Name: "worker-3", Replicas: 1}, false},
		{Service{Name: "delivery", Replicas: 1}, false},
		// A managed pool keeps at least Min workers.
		{Service{Name: "upkeep", Replicas: 1}, true},
	}
	for _, tt := range tests {
		if got := d.ServiceRequired(tt.service); got != tt.want {
			t.Errorf("ServiceRequired(%s) = %v, want %v", tt.service.Name, got, tt.want)
		}
	}

	if !(&Deployment{}).ServiceRequired(Service{Name: "app", Replicas: 1}) {
		t.Error("a service of a deployment without metadata must be required")
	}
}

func TestServicesDown(t *testing.T) {
	d := &Deployment{
		Metadata: &ServiceMetadata{ServiceSettings: map[string]ServiceSettings{"reports": {AllowDown: true}}},
		Services: []Service{
			{Name: "app", Replicas: 1, RunningReplicas: 1},
			{Name: "queue", Replicas: 1},
			{Name: "setup", Replicas: 1, RunsOnce: true},
			{Name: "reports", Replicas: 1},
			{Name: "mailer", Replicas: 1},
		},
	}
	if got, want := d.ServicesDown(), []string{"queue", "mailer"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ServicesDown() = %v, want %v", got, want)
	}
}

func TestStatusIsUp(t *testing.T) {
	for status, want := range map[string]bool{"running": true, "degraded": true, "stopped": false, "paused": false, "unknown": false, "error": false} {
		if got := StatusIsUp(status); got != want {
			t.Errorf("StatusIsUp(%q) = %v, want %v", status, got, want)
		}
	}
}

func TestAllowDownIsSavedButNotRenderedIntoCompose(t *testing.T) {
	s := ServiceSettings{AllowDown: true}
	if s.IsEmpty() {
		t.Error("settings that only allow the service to be down must still be saved")
	}
	if s.ChangesCompose() {
		t.Error("allow_down is not a compose setting")
	}
	if (ServiceSettings{}).ChangesCompose() || !(ServiceSettings{}).IsEmpty() {
		t.Error("empty settings must change nothing")
	}
}
