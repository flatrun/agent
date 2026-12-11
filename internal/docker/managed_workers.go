package docker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/flatrun/agent/pkg/models"
)

const workerSlotLabel = "io.flatrun.worker.slot"
const workerModeLabel = "io.flatrun.worker.mode"
const workerRootLabel = "io.flatrun.worker.root"
const workerDeploymentLabel = "io.flatrun.worker.deployment"
const workerMemoryLabel = "io.flatrun.worker.memory-bytes"

func slotName(deployment, service string, slot int) string {
	key := sha256.Sum256([]byte(deployment + "\x00" + service))
	return fmt.Sprintf("flatrun-worker-%x-%d", key[:12], slot)
}

func (m *Manager) ReconcileWorkerPool(ctx context.Context, deployment string, p models.WorkerPool, available uint64) (bool, error) {
	if m.apiClient == nil {
		return false, fmt.Errorf("worker pools require Docker")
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
	occupied := map[int]container.Summary{}
	probe := ""
	unmanaged := 0
	unmanagedPaused := 0
	pausedSlot := 0
	pausedCount := 0
	for _, c := range containers {
		if c.State == container.StateExited || c.State == container.StateDead {
			continue
		}
		service := c.Labels[composeServiceLabel]
		if service == p.ProbeService && c.State == container.StateRunning && !strings.EqualFold(c.Labels["com.docker.compose.oneoff"], "true") {
			probe = c.ID
		}
		if service != p.Service {
			continue
		}
		slot, err := strconv.Atoi(c.Labels[workerSlotLabel])
		if err != nil || slot < 1 || c.Labels[workerRootLabel] != m.workerRootID() || !slices.Contains(c.Names, "/"+slotName(deployment, service, slot)) {
			unmanaged++
			if c.State == container.StatePaused {
				unmanagedPaused++
			}
			continue
		}
		occupied[slot] = c
		if c.State == container.StatePaused {
			pausedCount++
			if pausedSlot == 0 || slot < pausedSlot {
				pausedSlot = slot
			}
		}
	}
	key := slotName(deployment, p.Service, 0)
	if probe == "" {
		delete(m.poolIdleSince, key)
		return false, nil
	}
	demand, err := m.poolDemand(ctx, d.Path, p, probe)
	if err != nil {
		delete(m.poolIdleSince, key)
		return false, err
	}
	for slot, c := range occupied {
		if c.State == container.StateRunning && c.Labels[workerModeLabel] != workerMode(p, slot) {
			return m.drainWorker(ctx, c.ID)
		}
	}
	target := min(p.Max, max(p.Min, demand))
	count := len(occupied) + unmanaged
	active := count - pausedCount - unmanagedPaused
	if active < target && pausedSlot != 0 {
		delete(m.poolIdleSince, key)
		return m.resumePoolWorker(ctx, occupied[pausedSlot].ID, available)
	}
	if active <= target {
		delete(m.poolIdleSince, key)
	}
	if active == target || (active < target && count >= p.Max) {
		return false, nil
	}
	if active < target {
		fits, err := m.workerMemoryFits(ctx, available, p.WorkerMemoryBytes)
		if !fits || err != nil {
			return false, err
		}
		slot := 1
		for occupied[slot].ID != "" {
			slot++
		}
		args := []string{"run", "--detach", "--rm", "--no-deps", "--pull", "never", "-T",
			"--name", slotName(deployment, p.Service, slot),
			"--label", workerSlotLabel + "=" + strconv.Itoa(slot),
			"--label", workerModeLabel + "=" + workerMode(p, slot),
			"--label", workerMemoryLabel + "=" + strconv.FormatUint(p.WorkerMemoryBytes, 10),
			"--label", workerDeploymentLabel + "=" + deployment,
			"--label", workerRootLabel + "=" + m.workerRootID(),
		}
		if p.Type == "sourceant" {
			args = append(args, "--entrypoint", "sourceant")
		}
		args = append(args, "--", p.Service)
		if p.Type == "sourceant" {
			args = append(args, "work", "--lane", p.WorkerLane())
			if slot > p.Min {
				args = append(args, "--idle-timeout", strconv.Itoa(poolIdleSeconds(p)))
			}
		}
		_, err = m.executor.runCompose(d.Path, []RunOption{WithContext(ctx)}, args...)
		return err == nil, err
	}
	if m.poolIdleSince == nil {
		m.poolIdleSince = make(map[string]time.Time)
	}
	now := time.Now()
	since, ok := m.poolIdleSince[key]
	if !ok {
		m.poolIdleSince[key] = now
		return false, nil
	}
	idle := poolIdleSeconds(p)
	if now.Sub(since) < time.Duration(idle)*time.Second {
		return false, nil
	}
	victim := 0
	for slot, c := range occupied {
		if slot > victim && c.State == container.StateRunning {
			victim = slot
		}
	}
	if victim == 0 {
		return false, nil
	}
	// A graceful signal has no Docker stop deadline. A long job may outlive any cooldown.
	m.poolIdleSince[key] = now
	return m.drainWorker(ctx, occupied[victim].ID)
}

func (m *Manager) poolDemand(ctx context.Context, path string, p models.WorkerPool, probe string) (int, error) {
	if command := p.DemandCommand(); len(command) > 0 {
		args := []string{"exec", "-T"}
		if p.Type == "sourceant" {
			args = append(args, "-e", "LOG_DRIVER=stderr", "-e", "DEBUG_MODE=false")
		}
		args = append(args, "--", p.ProbeService)
		args = append(args, command...)
		out, err := m.executor.runCompose(path, []RunOption{WithContext(ctx)}, args...)
		if err != nil {
			return 0, fmt.Errorf("%s demand probe failed", p.Type)
		}
		n, err := strconv.Atoi(strings.TrimSpace(out))
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid %s demand", p.Type)
		}
		if p.JobsPerWorker > 1 && n > 0 {
			n = 1 + (n-1)/p.JobsPerWorker
		}
		return n, nil
	}
	raw, err := m.readDemandFile(ctx, probe)
	if err != nil {
		return 0, err
	}
	var report struct {
		Workers    *int  `json:"workers"`
		ObservedAt int64 `json:"observed_at"`
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil || report.Workers == nil || *report.Workers < 0 {
		return 0, fmt.Errorf("invalid worker demand")
	}
	age := time.Since(time.Unix(report.ObservedAt, 0))
	if age < 0 || age > time.Minute {
		return 0, fmt.Errorf("worker demand outside freshness window")
	}
	return *report.Workers, nil
}

// MemAvailable already excludes resident anonymous pages. Reserve the remainder
// of each active worker's declared peak, including containers still starting.
func (m *Manager) workerMemoryFits(ctx context.Context, available, requested uint64) (bool, error) {
	if requested > available {
		return false, nil
	}
	deployments, err := m.FindDeployments()
	if err != nil {
		return false, err
	}
	named := make(map[[2]string]uint64)
	for _, d := range deployments {
		if d.Metadata == nil {
			continue
		}
		for _, pool := range d.Metadata.WorkerPools {
			if pool.Type != "" {
				continue
			}
			project := m.executor.getProjectName(d.Path)
			for _, service := range pool.Services {
				named[[2]string{project, service}] = pool.WorkerMemoryBytes
			}
		}
	}
	containers, err := m.apiClient.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", composeProjectLabel))})
	if err != nil {
		return false, err
	}
	headroom := available - requested
	for _, c := range containers {
		if c.State == container.StateExited || c.State == container.StateDead {
			continue
		}
		peak := named[[2]string{c.Labels[composeProjectLabel], c.Labels[composeServiceLabel]}]
		if label, ok := c.Labels[workerMemoryLabel]; ok {
			reserved, err := strconv.ParseUint(label, 10, 64)
			if err != nil {
				return false, fmt.Errorf("invalid worker memory reservation")
			}
			peak = max(peak, reserved)
		}
		if peak == 0 {
			continue
		}
		if c.State == container.StateRunning {
			usage, err := m.apiClient.cli.ContainerStatsOneShot(ctx, c.ID)
			if err != nil {
				return false, err
			}
			var stats container.StatsResponse
			err = json.NewDecoder(usage.Body).Decode(&stats)
			usage.Body.Close()
			if err != nil {
				return false, err
			}
			resident := max(stats.MemoryStats.Stats["anon"], stats.MemoryStats.Stats["total_rss"])
			peak -= min(resident, peak)
		}
		if peak > headroom {
			return false, nil
		}
		headroom -= peak
	}
	return true, nil
}

func poolIdleSeconds(p models.WorkerPool) int {
	if p.IdleSeconds == 0 {
		return 60
	}
	return p.IdleSeconds
}

func (m *Manager) drainWorker(ctx context.Context, id string) (bool, error) {
	if m.drainingWorkers[id] {
		return false, nil
	}
	err := m.apiClient.cli.ContainerKill(ctx, id, "SIGTERM")
	if errdefs.IsNotFound(err) || errdefs.IsConflict(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if m.drainingWorkers == nil {
		m.drainingWorkers = make(map[string]bool)
	}
	m.drainingWorkers[id] = true
	return true, nil
}

// Only retire containers with the slot name issued by this agent for a project
// whose metadata was successfully read. An unreadable project is not a deletion.
func (m *Manager) DrainRemovedWorkerPools(ctx context.Context, projects map[string]map[string]bool) error {
	if m.apiClient == nil {
		return nil
	}
	workers, err := m.apiClient.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", workerDeploymentLabel), filters.Arg("label", workerRootLabel+"="+m.workerRootID()))})
	if err != nil {
		return err
	}
	alive := make(map[string]bool, len(workers))
	for _, c := range workers {
		alive[c.ID] = true
		deployment := c.Labels[workerDeploymentLabel]
		configured, known := projects[deployment]
		service := c.Labels[composeServiceLabel]
		slot, err := strconv.Atoi(c.Labels[workerSlotLabel])
		if !known || configured[service] || err != nil || slot < 1 || c.State != container.StateRunning || !slices.Contains(c.Names, "/"+slotName(deployment, service, slot)) {
			continue
		}
		if _, err = m.drainWorker(ctx, c.ID); err != nil {
			return err
		}
		delete(m.poolIdleSince, slotName(deployment, service, 0))
	}
	for id := range m.drainingWorkers {
		if !alive[id] {
			delete(m.drainingWorkers, id)
		}
	}
	return nil
}

func (m *Manager) workerRootID() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(m.basePath))) }

func workerMode(p models.WorkerPool, slot int) string {
	idle := 0
	if p.Type == "sourceant" && slot > p.Min {
		idle = poolIdleSeconds(p)
	}
	return fmt.Sprintf("%s.%s.%d.%d", p.Type, p.WorkerLane(), idle, p.WorkerMemoryBytes)
}

func (m *Manager) resumePoolWorker(ctx context.Context, id string, available uint64) (bool, error) {
	// The paused container already holds its slot and its peak reservation.
	fits, err := m.workerMemoryFits(ctx, available, 0)
	if err != nil || !fits {
		return false, err
	}
	err = m.apiClient.cli.ContainerUnpause(ctx, id)
	return err == nil, err
}
