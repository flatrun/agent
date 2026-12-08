package api

import (
	"context"
	"log"
	"time"

	"github.com/flatrun/agent/internal/system"
	"github.com/flatrun/agent/pkg/config"
)

func (s *Server) runWorkerPools(ctx context.Context, pools []config.WorkerPool) {
	assigned := make(map[[2]string]bool)
	for _, pool := range pools {
		if len(pool.Services) < 2 || pool.Deployment == "" || pool.MinAvailableBytes == 0 {
			log.Print("Worker pools require a deployment, at least two services and a memory threshold")
			return
		}
		for _, service := range pool.Services {
			key := [2]string{pool.Deployment, service}
			if service == "" || assigned[key] {
				log.Printf("Invalid or overlapping worker pool service in %s", pool.Deployment)
				return
			}
			assigned[key] = true
		}
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, pool := range pools {
				tick, cancel := context.WithTimeout(ctx, 10*time.Second)
				started, err := s.wakePoolWorker(tick, pool)
				cancel()
				if err != nil {
					log.Printf("Worker pool %s/%s: %v", pool.Deployment, pool.Services[0], err)
				}
				if started {
					break
				}
			}
		}
	}
}

func (s *Server) wakePoolWorker(ctx context.Context, pool config.WorkerPool) (bool, error) {
	memory, err := system.GetMemoryStats()
	if err != nil || memory.Available < pool.MinAvailableBytes {
		return false, err
	}
	return s.manager.WakePoolWorker(ctx, pool.Deployment, pool.Services)
}
