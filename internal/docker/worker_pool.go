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
)

func (m *Manager) WakePoolWorker(ctx context.Context, deployment string, slots []string) (bool, error) {
	if m.apiClient == nil || len(slots) < 2 {
		return false, fmt.Errorf("worker pool requires Docker and at least two services")
	}
	m.mu.RLock()
	d, err := m.discovery.GetDeployment(deployment)
	m.mu.RUnlock()
	if err != nil {
		return false, err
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
	stream, stat, err := m.apiClient.cli.CopyFromContainer(ctx, warm.ID, "/tmp/worker-demand.json")
	if err != nil {
		return false, err
	}
	defer stream.Close()
	if !stat.Mode.IsRegular() || stat.Size > 256 {
		return false, fmt.Errorf("expected a worker demand file of at most 256 bytes")
	}
	archive := tar.NewReader(io.LimitReader(stream, 8192))
	header, err := archive.Next()
	if err != nil {
		return false, err
	}
	if header.Typeflag != tar.TypeReg || header.Size != stat.Size {
		return false, fmt.Errorf("invalid worker demand file")
	}
	report, err := io.ReadAll(archive)
	if err != nil {
		return false, err
	}
	id, err := nextPoolWorker(services, slots, string(report), time.Now())
	if err != nil || id == "" {
		return false, err
	}
	err = m.apiClient.cli.ContainerStart(ctx, id, container.StartOptions{})
	return err == nil, err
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
	for _, name := range slots {
		svc := services[name]
		switch svc.State {
		case container.StateRunning, container.StateRestarting, container.StatePaused:
			active++
		case container.StateExited, container.StateCreated:
			if next == "" && name != slots[0] {
				next = svc.ID
			}
		default:
			return "", fmt.Errorf("missing or unavailable worker service %q", name)
		}
	}
	if active >= *demand.Workers {
		return "", nil
	}
	return next, nil
}
