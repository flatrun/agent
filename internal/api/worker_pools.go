package api

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/flatrun/agent/internal/system"
	"github.com/flatrun/agent/pkg/models"
)

func validateWorkerPools(pools []models.WorkerPool, services []models.Service) error {
	replicas := make(map[string]int, len(services))
	for _, service := range services {
		replicas[service.Name] = service.Replicas
	}
	used := make(map[string]bool)
	for _, pool := range pools {
		slots := pool.Services
		if pool.Type == "redis-lists" {
			if pool.ReadyList == "" || pool.ProcessingList == "" || pool.ReadyList == pool.ProcessingList || pool.JobsPerWorker < 0 {
				return fmt.Errorf("redis-lists requires distinct ready and processing list keys and nonnegative jobs_per_worker")
			}
		} else if pool.ReadyList != "" || pool.ProcessingList != "" || pool.JobsPerWorker != 0 {
			return fmt.Errorf("list keys and jobs_per_worker require redis-lists")
		}

		if pool.Type != "" {
			if pool.Type != "sourceant" && pool.Type != "file" && pool.Type != "redis-lists" {
				return fmt.Errorf("unknown worker pool type %q", pool.Type)
			}
			if len(slots) > 0 || pool.Service == pool.ProbeService || replicas[pool.ProbeService] != 1 || pool.Min < 0 || pool.Max < pool.Min || pool.IdleSeconds < 0 || pool.IdleSeconds > 86400 {
				return fmt.Errorf("worker pools require a distinct probe service, valid min/max and an idle timeout of up to one day")
			}
			if pool.Type != "sourceant" && (!pool.DrainOnTerm || pool.Lane != "") {
				return fmt.Errorf("custom workers require a worker that drains on SIGTERM and do not accept a lane")
			}
			if pool.Type == "sourceant" && pool.Lane != "" && pool.Lane != "all" && pool.Lane != "interactive" && pool.Lane != "background" && pool.Lane != "batch" {
				return fmt.Errorf("invalid Sourceant queue lane")
			}
			slots = []string{pool.Service}
		} else if pool.Service != "" || pool.ProbeService != "" || pool.Min != 0 || pool.Max != 0 || pool.IdleSeconds != 0 || pool.Lane != "" || pool.DrainOnTerm {
			return fmt.Errorf("managed worker pools require a type")
		}
		if pool.WorkerMemoryBytes == 0 {
			return fmt.Errorf("worker_memory_bytes must be positive")
		}
		if pool.Type == "" && len(slots) < 2 {
			return fmt.Errorf("named worker pools require at least two services")
		}
		for _, name := range slots {
			if replicas[name] != 1 {
				return fmt.Errorf("worker service %q must declare exactly one replica in this deployment", name)
			}
			if used[name] {
				return fmt.Errorf("worker service %q belongs to more than one slot", name)
			}
			used[name] = true
		}
	}
	for _, p := range pools {
		if p.Type != "" && used[p.ProbeService] {
			return fmt.Errorf("a demand probe must run independently of every worker pool")
		}
	}
	return nil
}

func (s *Server) runWorkerPools(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkWorkerPools(ctx, s.wakePoolWorker)
		}
	}
}

func (s *Server) checkWorkerPools(ctx context.Context, wake func(context.Context, string, models.WorkerPool) (bool, error)) {
	deployments, err := s.manager.FindDeployments()
	if err != nil {
		log.Printf("Discover worker pools: %v", err)
		return
	}
	type projectPool struct {
		deployment string
		pool       models.WorkerPool
	}
	var pools []projectPool
	configured := make(map[string]map[string]bool)
	for _, d := range deployments {
		if d.Metadata == nil {
			continue
		}
		if err := validateWorkerPools(d.Metadata.WorkerPools, d.Services); err != nil {
			log.Printf("Worker pools in %s: %v", d.Name, err)
			continue
		}
		configured[d.Name] = make(map[string]bool)
		for _, pool := range d.Metadata.WorkerPools {
			if pool.Type != "" {
				configured[d.Name][pool.Service] = true
			}
			if command := pool.DemandCommand(); len(command) > 0 {
				blocked, _, err := protectedCommandBlocked(d.Metadata.ProtectedMode, strings.Join(command, " "))
				if blocked || err != nil || protectedActionBlocked(d.Metadata.ProtectedMode, protectedActionExec) {
					continue
				}
			}
			pools = append(pools, projectPool{d.Name, pool})
		}
	}
	cleanup, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = s.manager.DrainRemovedWorkerPools(cleanup, configured)
	cancel()
	if err != nil {
		log.Printf("Check retired worker pools: %v", err)
	}
	for offset := range len(pools) {
		index := (s.workerPoolCursor + offset) % len(pools)
		entry := pools[index]
		if ctx.Err() != nil {
			return
		}
		tick, cancel := context.WithTimeout(ctx, 10*time.Second)
		started, err := wake(tick, entry.deployment, entry.pool)
		cancel()
		if err != nil {
			log.Printf("Worker pools in %s: %v", entry.deployment, err)
		}
		if started {
			s.workerPoolCursor = (index + 1) % len(pools)
			return
		}
	}
}

func (s *Server) wakePoolWorker(ctx context.Context, deployment string, pool models.WorkerPool) (bool, error) {
	memory, err := system.GetMemoryStats()
	if err != nil {
		return false, err
	}
	reserve := s.config.Capacity.HostMemoryReserve
	fits := memory.Available >= reserve && memory.Available-reserve >= pool.WorkerMemoryBytes
	if pool.Type != "" {
		return s.manager.ReconcileWorkerPool(ctx, deployment, pool, memory.Available-min(memory.Available, reserve))
	}
	if !fits {
		return false, nil
	}
	return s.manager.WakePoolWorker(ctx, deployment, pool.Services)
}
