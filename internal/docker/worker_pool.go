package docker

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/flatrun/agent/pkg/models"
)

func (m *Manager) WakePoolWorker(ctx context.Context, deployment string, pool models.WorkerPool, available uint64) (bool, error) {
	slots := pool.Services
	if m.apiClient == nil || len(slots) < 2 {
		return false, fmt.Errorf("worker pool requires Docker and at least two services")
	}
	m.mu.RLock()
	d, err := m.discovery.GetDeployment(deployment)
	m.mu.RUnlock()
	if err != nil {
		return false, err
	}
	declared := make(map[string]int, len(d.Services))
	for _, service := range d.Services {
		declared[service.Name] = service.Replicas
	}
	for _, name := range slots {
		if declared[name] != 1 {
			return false, fmt.Errorf("worker service %q must declare exactly one replica", name)
		}
	}
	containers, err := m.apiClient.ListServiceContainers(ctx, m.executor.getProjectName(d.Path))
	if err != nil {
		return false, err
	}
	services := make(map[string]container.Summary, len(slots))
	for _, c := range containers {
		service := c.Labels[composeServiceLabel]
		if !slices.Contains(slots, service) {
			continue
		}
		if _, exists := services[service]; exists {
			return false, fmt.Errorf("multiple containers for worker service %q", service)
		}
		services[service] = c
	}
	warm := services[slots[0]]
	if warm.State != container.StateRunning {
		return false, nil
	}
	report, err := m.readDemandFile(ctx, warm.ID)
	if err != nil {
		return false, err
	}
	service, err := nextPoolWorker(services, slots, report, time.Now())
	if err != nil || service == "" {
		return false, err
	}
	if c := services[service]; c.State == container.StatePaused {
		return m.resumePoolWorker(ctx, c.ID, available)
	}
	fits, err := m.workerMemoryFits(ctx, available, pool.WorkerMemoryBytes)
	if err != nil || !fits {
		return false, err
	}
	_, err = m.executor.runCompose(d.Path, []RunOption{WithContext(ctx)}, "up", "-d", "--no-deps", "--no-build", "--pull", "never", "--", service)
	return err == nil, err
}

func (m *Manager) readDemandFile(ctx context.Context, id string) (string, error) {
	stream, stat, err := m.apiClient.cli.CopyFromContainer(ctx, id, "/tmp/worker-demand.json")
	if err != nil {
		return "", err
	}
	defer stream.Close()
	if !stat.Mode.IsRegular() || stat.Size > 256 {
		return "", fmt.Errorf("expected a worker demand file of at most 256 bytes")
	}
	archive := tar.NewReader(io.LimitReader(stream, 8192))
	header, err := archive.Next()
	if err != nil {
		return "", err
	}
	if header.Typeflag != tar.TypeReg || header.Size != stat.Size {
		return "", fmt.Errorf("invalid worker demand file")
	}
	report, err := io.ReadAll(archive)
	if err != nil {
		return "", err
	}
	return string(report), nil
}

func nextPoolWorker(services map[string]container.Summary, slots []string, report string, now time.Time) (string, error) {
	var demand struct {
		Workers    *int  `json:"workers"`
		ObservedAt int64 `json:"observed_at"`
	}
	if err := json.Unmarshal([]byte(report), &demand); err != nil || demand.Workers == nil || *demand.Workers < 0 {
		return "", fmt.Errorf("invalid worker demand")
	}
	age := now.Sub(time.Unix(demand.ObservedAt, 0))
	if age < 0 || age > time.Minute {
		return "", nil
	}
	active := 0
	next := ""
	paused := ""
	for _, name := range slots {
		svc := services[name]
		switch svc.State {
		case container.StatePaused:
			if paused == "" && name != slots[0] {
				paused = name
			}
		case container.StateRunning, container.StateRestarting:
			active++
		case "", container.StateExited, container.StateCreated:
			if next == "" && name != slots[0] {
				next = name
			}
		default:
			return "", fmt.Errorf("missing or unavailable worker service %q", name)
		}
	}
	if active >= *demand.Workers {
		return "", nil
	}
	if next == "" {
		next = paused
	}
	return next, nil
}
