package api

import (
	"context"
	"fmt"
	"log"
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
		if len(pool.Services) < 2 || pool.WorkerMemoryBytes == 0 {
			return fmt.Errorf("worker pools require at least two services and a positive worker_memory_bytes")
		}
		for _, name := range pool.Services {
			if replicas[name] != 1 {
				return fmt.Errorf("worker service %q must declare exactly one replica in this deployment", name)
			}
			if used[name] {
				return fmt.Errorf("worker service %q belongs to more than one slot", name)
			}
			used[name] = true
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
	for _, d := range deployments {
		if d.Metadata == nil || len(d.Metadata.WorkerPools) == 0 {
			continue
		}
		if err := validateWorkerPools(d.Metadata.WorkerPools, d.Services); err != nil {
			log.Printf("Worker pools in %s: %v", d.Name, err)
			continue
		}
		for _, pool := range d.Metadata.WorkerPools {
			if ctx.Err() != nil {
				return
			}
			tick, cancel := context.WithTimeout(ctx, 10*time.Second)
			started, err := wake(tick, d.Name, pool)
			cancel()
			if err != nil {
				log.Printf("Worker pool %s/%s: %v", d.Name, pool.Services[0], err)
			}
			if started {
				return
			}
		}
	}
}

func (s *Server) wakePoolWorker(ctx context.Context, deployment string, pool models.WorkerPool) (bool, error) {
	memory, err := system.GetMemoryStats()
	if err != nil {
		return false, err
	}
	reserve := s.config.Capacity.HostMemoryReserve
	if memory.Available < reserve || memory.Available-reserve < pool.WorkerMemoryBytes {
		return false, nil
	}
	return s.manager.WakePoolWorker(ctx, deployment, pool.Services)
}
