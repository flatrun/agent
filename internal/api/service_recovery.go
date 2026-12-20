package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flatrun/agent/internal/events"
	"github.com/flatrun/agent/pkg/models"
)

const (
	recoveryGrace       = time.Minute
	recoveryCooldown    = 2 * time.Minute
	maxRecoveryAttempts = 3
	recoverySource      = "deployments"
)

// stoppedServices remembers services an operator stopped through FlatRun, so
// recovery leaves them stopped. It is kept on disk so an agent restart does
// not undo the operator's stop.
type stoppedServices struct {
	path string
	mu   sync.Mutex
	set  map[string]map[string]bool
}

func newStoppedServices(deploymentsPath string) *stoppedServices {
	s := &stoppedServices{
		path: filepath.Join(deploymentsPath, ".flatrun", "stopped-services.json"),
		set:  map[string]map[string]bool{},
	}
	data, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(data, &s.set); err != nil {
			log.Printf("Warning: ignoring unreadable %s: %v", s.path, err)
			s.set = map[string]map[string]bool{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("Warning: could not read %s: %v", s.path, err)
	}
	return s
}

func (s *stoppedServices) has(deployment, service string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.set[deployment][service]
}

func (s *stoppedServices) stop(deployment, service string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.set[deployment] == nil {
		s.set[deployment] = map[string]bool{}
	}
	if s.set[deployment][service] {
		return
	}
	s.set[deployment][service] = true
	s.saveLocked()
}

func (s *stoppedServices) start(deployment, service string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.set[deployment][service] {
		return
	}
	delete(s.set[deployment], service)
	if len(s.set[deployment]) == 0 {
		delete(s.set, deployment)
	}
	s.saveLocked()
}

func (s *stoppedServices) startAll(deployment string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.set[deployment]; !ok {
		return
	}
	delete(s.set, deployment)
	s.saveLocked()
}

func (s *stoppedServices) saveLocked() {
	data, err := json.Marshal(s.set)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(s.path), 0755)
	}
	if err == nil {
		err = os.WriteFile(s.path, data, 0644)
	}
	if err != nil {
		log.Printf("Warning: could not save %s: %v", s.path, err)
	}
}

// serviceRecovery tracks needed services that have no running container:
// when each went down, how often it was started since, and which deployments
// have an open alert.
type serviceRecovery struct {
	mu        sync.Mutex
	downSince map[string]time.Time
	attempts  map[string]int
	lastTry   map[string]time.Time
	gaveUp    map[string]bool
	alerted   map[string]bool
	// seeded is set once open alerts from before an agent restart are known,
	// so they still resolve.
	seeded bool
}

func newServiceRecovery() *serviceRecovery {
	return &serviceRecovery{
		downSince: map[string]time.Time{},
		attempts:  map[string]int{},
		lastTry:   map[string]time.Time{},
		gaveUp:    map[string]bool{},
		alerted:   map[string]bool{},
	}
}

func recoveryKey(deployment, service string) string { return deployment + "/" + service }

func (r *serviceRecovery) forget(key string) {
	delete(r.downSince, key)
	delete(r.attempts, key)
	delete(r.lastTry, key)
	delete(r.gaveUp, key)
}

func (s *Server) runServiceRecovery(ctx context.Context) {
	interval := s.config.Health.CheckInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkNeededServices(time.Now())
		}
	}
}

// checkNeededServices alerts on and starts services a deployment needs that
// have been down for longer than the grace period, which lets a deploy or a
// restart finish before anything is reported.
func (s *Server) checkNeededServices(now time.Time) {
	r := s.recovery
	if r == nil {
		return
	}
	deployments, err := s.manager.ListDeployments()
	if err != nil {
		log.Printf("Check needed services: %v", err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.seeded {
		r.seeded = true
		if s.notify != nil {
			for _, incident := range s.notify.Incidents() {
				if incident.Status == events.IncidentOpen && strings.HasPrefix(incident.CorrelationKey, servicesDownCorrelation("")) {
					r.alerted[strings.TrimPrefix(incident.CorrelationKey, servicesDownCorrelation(""))] = true
				}
			}
		}
	}

	seen := map[string]bool{}
	for i := range deployments {
		d := &deployments[i]
		var down []string
		if d.Status == string(models.StatusDegraded) {
			down = d.ServicesDown()
		}
		for _, service := range down {
			seen[recoveryKey(d.Name, service)] = true
		}
		if len(down) == 0 {
			if r.alerted[d.Name] {
				s.publishServicesUp(d.Name, now)
				delete(r.alerted, d.Name)
			}
			continue
		}
		var overdue []string
		for _, service := range down {
			key := recoveryKey(d.Name, service)
			since, ok := r.downSince[key]
			if !ok {
				r.downSince[key] = now
				continue
			}
			if now.Sub(since) >= recoveryGrace {
				overdue = append(overdue, service)
			}
		}
		if len(overdue) == 0 {
			continue
		}
		if !r.alerted[d.Name] {
			s.publishServicesDown(d.Name, overdue, now)
			r.alerted[d.Name] = true
		}
		if !s.config.Health.RecoversServices() || s.jobs.activeFor(d.Name) != nil {
			continue
		}
		for _, service := range overdue {
			s.recoverService(d.Name, service, now)
		}
	}
	for key := range r.downSince {
		if !seen[key] {
			if r.gaveUp[key] {
				s.publishRecoveryResolved(key, now)
			}
			r.forget(key)
		}
	}
}

// recoverService starts one service, bounded by a cooldown and a number of
// attempts per outage so a service that cannot start is not started forever.
// Callers hold r.mu.
func (s *Server) recoverService(deployment, service string, now time.Time) {
	r := s.recovery
	key := recoveryKey(deployment, service)
	if s.stopped.has(deployment, service) || r.gaveUp[key] {
		return
	}
	if last, ok := r.lastTry[key]; ok && now.Sub(last) < recoveryCooldown {
		return
	}
	if r.attempts[key] >= maxRecoveryAttempts {
		r.gaveUp[key] = true
		s.publish(events.Event{
			Source: recoverySource, Type: "service.recovery_exhausted", Severity: events.SeverityCritical,
			Title:          fmt.Sprintf("%s in %s is still down", service, deployment),
			Message:        fmt.Sprintf("%s was started %d times and still has no running container. Nothing further will be tried automatically.", service, r.attempts[key]),
			Scope:          events.Scope{Node: s.nodeName(), Deployment: deployment},
			CorrelationKey: recoveryCorrelation(key),
			OccurredAt:     now,
			Attributes:     map[string]any{"service": service},
		})
		return
	}
	r.attempts[key]++
	r.lastTry[key] = now
	auth, opts := s.deploymentAuthOptions(deployment)
	output, err := s.manager.StartService(deployment, service, opts...)
	auth.Close()
	if err != nil {
		log.Printf("Recover %s in %s: %v: %s", service, deployment, err, strings.TrimSpace(output))
		return
	}
	s.publish(events.Event{
		Source: recoverySource, Type: "service.recovered", Severity: events.SeverityWarning,
		Title:          fmt.Sprintf("Started %s in %s", service, deployment),
		Message:        fmt.Sprintf("%s had no running container, so FlatRun started it.", service),
		Scope:          events.Scope{Node: s.nodeName(), Deployment: deployment},
		CorrelationKey: servicesDownCorrelation(deployment),
		OccurredAt:     now,
		Attributes:     map[string]any{"service": service},
	})
}

// noteServiceAction records an operator's stop so recovery leaves the
// service stopped, and forgets it once the operator starts the service again.
func (s *Server) noteServiceAction(action, deployment, service string, err error) {
	if err != nil {
		return
	}
	switch action {
	case "stop":
		s.stopped.stop(deployment, service)
	case "start", "restart", "rebuild":
		s.stopped.start(deployment, service)
	}
}

func servicesDownCorrelation(deployment string) string { return "services-down:" + deployment }

// recoveryCorrelation keeps a service recovery gave up on in its own
// incident, so the alert is sent even while the deployment's alert is open.
func recoveryCorrelation(key string) string { return "service-recovery:" + key }

func (s *Server) publishServicesDown(deployment string, down []string, now time.Time) {
	sorted := append([]string(nil), down...)
	sort.Strings(sorted)
	s.publish(events.Event{
		Source: recoverySource, Type: "deployment.degraded", Severity: events.SeverityCritical,
		Title:          fmt.Sprintf("%s is missing a service", deployment),
		Message:        servicesDownDetail(sorted),
		Scope:          events.Scope{Node: s.nodeName(), Deployment: deployment},
		CorrelationKey: servicesDownCorrelation(deployment),
		OccurredAt:     now,
		Attributes:     map[string]any{"services": strings.Join(sorted, ",")},
	})
}

func (s *Server) publishServicesUp(deployment string, now time.Time) {
	s.publish(events.Event{
		Source: recoverySource, Type: "deployment.degraded", Severity: events.SeverityInfo,
		Title:          fmt.Sprintf("%s has every service it needs", deployment),
		Message:        "Every service the deployment needs is running.",
		Scope:          events.Scope{Node: s.nodeName(), Deployment: deployment},
		CorrelationKey: servicesDownCorrelation(deployment),
		OccurredAt:     now,
		Resolved:       true,
	})
}

func (s *Server) publishRecoveryResolved(key string, now time.Time) {
	deployment, service, _ := strings.Cut(key, "/")
	s.publish(events.Event{
		Source: recoverySource, Type: "service.recovery_exhausted", Severity: events.SeverityInfo,
		Title:          fmt.Sprintf("%s in %s is running again", service, deployment),
		Message:        fmt.Sprintf("%s has a running container again.", service),
		Scope:          events.Scope{Node: s.nodeName(), Deployment: deployment},
		CorrelationKey: recoveryCorrelation(key),
		OccurredAt:     now,
		Attributes:     map[string]any{"service": service},
		Resolved:       true,
	})
}

func (s *Server) publish(event events.Event) {
	if s.notify == nil {
		return
	}
	if _, err := s.notify.Publish(event); err != nil {
		log.Printf("Publish %s for %s: %v", event.Type, event.Scope.Deployment, err)
	}
}

func (s *Server) nodeName() string {
	if s.config.Cluster.ServerName != "" {
		return s.config.Cluster.ServerName
	}
	name, _ := os.Hostname()
	return name
}
