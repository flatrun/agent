package runs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/flatrun/agent/internal/runtimes"
	"github.com/google/uuid"
)

var ErrMemoryBudget = errors.New("run must request a positive memory size within the configured budget")

var ErrQueueFull = errors.New("run queue is full")

var knownRuntimeTypes = []runtimes.Type{runtimes.TypeDocker, runtimes.TypeFirecracker, runtimes.TypeTart}

var ErrClosed = errors.New("runs manager is closed")

type Preparation struct {
	Assignee string
	Key      string
	Apply    func(context.Context, map[string]string) (bool, error)
}

type pending struct {
	preparation Preparation
	reservation uint64
	run         Run
	secrets     map[string]string
	ctx         context.Context
	cancel      context.CancelFunc
}

type Manager struct {
	Store          *Store
	root           string
	runtimes       map[runtimes.Type]runtimes.Runtime
	recoveryErrors map[runtimes.Type]error
	mu             sync.Mutex
	queue          []*pending
	ready          *sync.Cond
	cleanupCtx     context.Context
	stopCleanup    context.CancelFunc
	memoryBudget   uint64
	reserved       uint64
	active         map[string]*pending
	closed         bool
	wg             sync.WaitGroup
}

func NewManager(root string, runtime runtimes.Runtime, workers int, additional ...runtimes.Runtime) (*Manager, error) {
	return NewManagerWithMemoryBudget(root, runtime, workers, 0, additional...)
}

func NewManagerWithMemoryBudget(root string, runtime runtimes.Runtime, workers int, budget uint64, additional ...runtimes.Runtime) (*Manager, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := NewStore(root)
	if err != nil {
		return nil, err
	}
	initialized := false
	defer func() {
		if !initialized {
			store.Close()
		}
	}()
	if err := store.Recover(); err != nil {
		return nil, err
	}
	runtimeMap := map[runtimes.Type]runtimes.Runtime{}
	for _, rt := range append([]runtimes.Runtime{runtime}, additional...) {
		runtimeMap[rt.Type()] = rt
	}
	recoveryErrors := map[runtimes.Type]error{}
	for _, kind := range knownRuntimeTypes {
		rt, ok := runtimeMap[kind]
		if !ok {
			continue
		}
		if cleaner, ok := rt.(runtimes.LeftoverCleaner); ok {
			ids, err := cleaner.Leftovers(ctx)
			if err != nil {
				recoveryErrors[kind] = err
				continue
			}
			for _, id := range ids {
				if err := cleaner.DestroyByID(ctx, id); err != nil {
					recoveryErrors[kind] = errors.Join(recoveryErrors[kind], err)
				}
			}
		}
		if err := rt.Available(ctx); err != nil {
			log.Printf("Run runtime %s: %v", kind, err)
		}
	}
	if budget > 0 && len(recoveryErrors) > 0 {
		var failures []error
		for _, kind := range knownRuntimeTypes {
			if err := recoveryErrors[kind]; err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", kind, err))
			}
		}
		return nil, fmt.Errorf("cannot establish run memory budget after recovery: %w", errors.Join(failures...))
	}
	if workers <= 0 {
		workers = 2
	}
	manager := &Manager{
		Store:          store,
		root:           filepath.Join(root, ".flatrun", "runs"),
		runtimes:       runtimeMap,
		recoveryErrors: recoveryErrors,
		memoryBudget:   budget,
		active:         map[string]*pending{},
	}
	manager.cleanupCtx, manager.stopCleanup = context.WithCancel(context.Background())
	manager.ready = sync.NewCond(&manager.mu)
	for range workers {
		manager.wg.Add(1)
		go manager.worker()
	}
	initialized = true
	return manager, nil
}

func (m *Manager) Submit(owner int64, username string, spec Spec, secrets map[string]string) (*Run, error) {
	return m.SubmitPrepared(owner, username, spec, secrets, Preparation{})
}

func (m *Manager) SubmitPrepared(owner int64, username string, spec Spec, secrets map[string]string, preparation Preparation) (*Run, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if m.memoryBudget > 0 {
		if spec.Runtime == runtimes.TypeFirecracker {
			// Firecracker allocates whole MiB when configuring the guest.
			const mib = 1 << 20
			spec.MemoryBytes = (spec.MemoryBytes + mib - 1) &^ (mib - 1)
		}
		if spec.MemoryBytes == 0 || spec.MemoryBytes > m.memoryBudget {
			return nil, ErrMemoryBudget
		}
	}
	if err := m.CheckRuntime(context.Background(), spec.Runtime); err != nil {
		return nil, err
	}
	environment := map[string]string{}
	for name, value := range spec.Env {
		environment[name] = value
	}
	spec.Env = environment
	secretValues := map[string]string{}
	for name, value := range secrets {
		secretValues[name] = value
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if len(m.queue) >= 128 {
		return nil, ErrQueueFull
	}
	run := Run{
		ID:            uuid.NewString(),
		OwnerUserID:   owner,
		OwnerUsername: username,
		Runtime:       spec.Runtime,
		Spec:          spec,
		Status:        StatusQueued,
		Artifacts:     []Artifact{},
		CreatedAt:     time.Now().UTC(),
	}
	if err := m.Store.Save(&run); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	queued := &pending{preparation: preparation, run: run, secrets: secretValues, ctx: ctx, cancel: cancel}
	m.active[run.ID] = queued
	m.queue = append(m.queue, queued)
	m.ready.Signal()
	return &run, nil
}

func (m *Manager) CancelPending(key, assignedTo string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key == "" {
		return 0, nil
	}
	count := 0
	for _, job := range m.active {
		if job.preparation.Key == key && (assignedTo == "" || assignedTo != job.preparation.Assignee) {
			if err := m.cancelLocked(job); err != nil {
				return count, err
			}
			count++
		}
	}
	return count, nil
}

func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if job := m.active[id]; job != nil {
		return m.cancelLocked(job)
	}
	return nil
}

func (m *Manager) cancelLocked(job *pending) error {
	job.cancel()
	m.ready.Broadcast()
	if index := slices.Index(m.queue, job); index >= 0 {
		job.run.Status = StatusCancelled
		now := time.Now().UTC()
		job.run.FinishedAt = &now
		if err := m.Store.Save(&job.run); err != nil {
			return err
		}
		clear(job.secrets)
		m.queue = slices.Delete(m.queue, index, index+1)
		delete(m.active, job.run.ID)
	}
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.stopCleanup()
	for _, queued := range m.active {
		queued.cancel()
	}
	m.ready.Broadcast()
	m.mu.Unlock()
	m.wg.Wait()
	var failures []error
	for _, runtime := range m.runtimes {
		if closer, ok := runtime.(io.Closer); ok {
			failures = append(failures, closer.Close())
		}
	}
	failures = append(failures, m.Store.Close())
	return errors.Join(failures...)
}

func (m *Manager) LogPath(id string) string {
	return filepath.Join(m.root, id, "output.log")
}

func (m *Manager) ArtifactPath(id, name string) string {
	return filepath.Join(m.root, id, "artifacts", name)
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		queued := m.nextRun()
		m.mu.Unlock()
		if queued == nil {
			return
		}
		m.execute(queued)
	}
}

func (m *Manager) nextRun() *pending {
	for {
		for i, job := range m.queue {
			size := job.run.Spec.MemoryBytes
			if job.ctx.Err() == nil && m.memoryBudget > 0 {
				if size > m.memoryBudget-m.reserved {
					continue
				}
				m.reserved += size
				job.reservation = size
			}
			m.queue = slices.Delete(m.queue, i, i+1)
			return job
		}
		if m.closed {
			return nil
		}
		m.ready.Wait()
	}
}

func (m *Manager) finishRun(run *Run) {
	now := time.Now().UTC()
	run.FinishedAt = &now
	if err := m.Store.Save(run); err != nil {
		log.Printf("Run %s: cannot persist final status", run.ID)
	}
}

func (m *Manager) execute(queued *pending) {
	defer func() {
		m.mu.Lock()
		m.reserved -= queued.reservation
		m.ready.Broadcast()
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(queued.ctx, time.Duration(queued.run.Spec.TimeoutSeconds)*time.Second)
	defer cancel()
	m.mu.Lock()
	if queued.ctx.Err() != nil {
		clear(queued.secrets)
		queued.secrets = nil
		queued.run.Status = StatusCancelled
		m.finishRun(&queued.run)
		delete(m.active, queued.run.ID)
		m.mu.Unlock()
		return
	}
	queued.run.Status = StatusStarting
	if err := m.Store.Save(&queued.run); err != nil {
		queued.cancel()
		clear(queued.secrets)
		delete(m.active, queued.run.ID)
		m.mu.Unlock()
		log.Printf("Run %s: cannot persist starting status", queued.run.ID)
		return
	}
	run := queued.run
	m.mu.Unlock()
	defer func() {
		queued.cancel()
		clear(queued.secrets)
		m.mu.Lock()
		delete(m.active, run.ID)
		m.mu.Unlock()
	}()
	defer m.finishRun(&run)

	if prepare := queued.preparation.Apply; prepare != nil {
		needed, err := prepare(ctx, queued.secrets)
		switch {
		case queued.ctx.Err() != nil || (err == nil && !needed):
			run.Status = StatusCancelled
			return
		case err != nil:
			run.Status = StatusFailed
			run.Error = err.Error()
			return
		}
	}

	artifactDirectory := filepath.Join(m.root, run.ID, "artifacts")
	if err := os.MkdirAll(artifactDirectory, 0700); err != nil {
		run.Status = StatusFailed
		run.Error = "cannot create run directory"
		return
	}
	sanitizer := newRedactor(queued.secrets)
	instance, err := m.startRun(ctx, queued, &run)
	if instance != nil {
		defer func() {
			cleanupContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := instance.Destroy(cleanupContext); err != nil {
				if queued.reservation > 0 {
					m.wg.Add(1)
					go m.retryCleanup(instance, queued.reservation)
					queued.reservation = 0
				}
				run.Status = StatusFailed
				run.Error = sanitizer.redact(fmt.Sprintf("instance cleanup failed: %v", err))
			}
		}()
	}
	if err != nil {
		run.Status = StatusFailed
		if ctx.Err() != nil {
			run.Status = StatusCancelled
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				run.Status = StatusTimedOut
			}
		}
		run.Error = sanitizer.redact(err.Error())
		return
	}

	logContext, cancelLogs := context.WithCancel(context.Background())
	defer cancelLogs()
	logsDone := make(chan error, 1)
	go func() {
		logsDone <- m.collectLogs(logContext, run.ID, instance, sanitizer)
	}()
	m.waitRun(ctx, &run, instance, sanitizer)
	select {
	case logError := <-logsDone:
		if logError != nil {
			run.Error = sanitizer.redact(fmt.Sprintf("log collection failed: %v", logError))
			if run.Status == StatusSucceeded {
				run.Status = StatusFailed
			}
		}
	case <-time.After(3 * time.Second):
		run.Error = "log collection timed out"
		if run.Status == StatusSucceeded {
			run.Status = StatusFailed
		}
		cancelLogs()
		<-logsDone
	}
	m.collectArtifacts(&run, instance, artifactDirectory, sanitizer)
}

func (m *Manager) retryCleanup(instance runtimes.Instance, reservation uint64) {
	defer m.wg.Done()
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		select {
		case <-m.cleanupCtx.Done():
			return
		case <-time.After(delay):
		}
		ctx, cancel := context.WithTimeout(m.cleanupCtx, time.Minute)
		err := instance.Destroy(ctx)
		cancel()
		if err == nil {
			m.mu.Lock()
			m.reserved -= reservation
			m.ready.Broadcast()
			m.mu.Unlock()
			return
		}
	}
}

func (m *Manager) startRun(ctx context.Context, queued *pending, run *Run) (runtimes.Instance, error) {
	environment := map[string]string{}
	for name, value := range run.Spec.Env {
		environment[name] = value
	}
	for name, value := range queued.secrets {
		environment[name] = value
	}
	clear(queued.secrets)
	queued.secrets = nil
	defer clear(environment)
	instance, err := m.runtimes[run.Runtime].Create(ctx, runtimes.Spec{
		Image:                    run.Spec.Image,
		CacheKey:                 run.Spec.CacheKey,
		AllowPrivilegeEscalation: run.Spec.AllowPrivilegeEscalation,
		Command:                  run.Spec.Command,
		Env:                      environment,
		WorkDir:                  run.Spec.WorkDir,
		Resources:                runtimes.Resources{CPUs: run.Spec.CPUs, Memory: run.Spec.MemoryBytes},
		Network:                  runtimes.Network{Egress: run.Spec.Egress},
	})
	if err != nil {
		return instance, fmt.Errorf("instance creation failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return instance, err
	}
	if err := instance.Start(ctx); err != nil {
		return instance, fmt.Errorf("instance start failed: %w", err)
	}
	now := time.Now().UTC()
	run.StartedAt = &now
	run.Status = StatusRunning
	m.mu.Lock()
	queued.preparation.Key = ""
	queued.run.Status = StatusRunning
	err = m.Store.Save(run)
	m.mu.Unlock()
	if err != nil {
		return instance, fmt.Errorf("cannot persist running status: %w", err)
	}
	return instance, nil
}

func (m *Manager) waitRun(ctx context.Context, run *Run, instance runtimes.Instance, sanitizer redactor) {
	exit, err := instance.Wait(ctx)
	cause := ctx.Err()
	run.Status = StatusSucceeded
	if cause != nil {
		stopContext, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		stopError := instance.Stop(stopContext, time.Second)
		cancelStop()
		run.Status = StatusCancelled
		if errors.Is(cause, context.DeadlineExceeded) {
			run.Status = StatusTimedOut
		}
		if stopError != nil {
			run.Error = sanitizer.redact(fmt.Sprintf("instance stop failed: %v", stopError))
		}
	} else if err != nil {
		run.Status = StatusFailed
		run.Error = sanitizer.redact(fmt.Sprintf("instance wait failed: %v", err))
	} else {
		run.ExitCode = &exit.Code
		if exit.Code != 0 {
			run.Status = StatusFailed
		}
	}
}

func (m *Manager) collectLogs(ctx context.Context, id string, instance runtimes.Instance, sanitizer redactor) error {
	output, err := os.OpenFile(m.LogPath(id), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	stream, err := instance.Logs(ctx, true)
	if err != nil {
		return err
	}
	defer stream.Close()
	return sanitizer.copy(output, stream)
}

func (m *Manager) collectArtifacts(run *Run, instance runtimes.Instance, directory string, sanitizer redactor) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, artifactPath := range run.Spec.ArtifactPaths {
		stream, err := instance.CopyOut(ctx, artifactPath)
		if err != nil {
			run.Error = sanitizer.redact(fmt.Sprintf("artifact collection failed: %v", err))
			continue
		}
		name := path.Base(artifactPath) + ".tar"
		output, err := os.OpenFile(filepath.Join(directory, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			stream.Close()
			run.Error = "artifact storage failed"
			continue
		}
		size, copyError := io.Copy(output, stream)
		closeError := output.Close()
		stream.Close()
		if copyError != nil || closeError != nil {
			run.Error = "artifact storage failed"
			continue
		}
		run.Artifacts = append(run.Artifacts, Artifact{Name: name, Size: size})
	}
}

var ErrUnknownRuntime = errors.New("unknown runtime")

type RuntimeStatus struct {
	Type      runtimes.Type         `json:"type"`
	Available bool                  `json:"available"`
	Reason    string                `json:"reason,omitempty"`
	WarmPools []runtimes.PoolStatus `json:"warm_pools,omitempty"`
}

func (m *Manager) CheckRuntime(ctx context.Context, kind runtimes.Type) error {
	rt, ok := m.runtimes[kind]
	if !ok {
		for _, known := range knownRuntimeTypes {
			if known == kind {
				return fmt.Errorf("%w: %s: not configured on this node", runtimes.ErrUnavailable, kind)
			}
		}
		return fmt.Errorf("%w: %s", ErrUnknownRuntime, kind)
	}
	if err := m.recoveryErrors[kind]; err != nil {
		return fmt.Errorf("%w: %s recovery: %v", runtimes.ErrUnavailable, kind, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return rt.Available(ctx)
}

func (m *Manager) Runtimes(ctx context.Context) []RuntimeStatus {
	result := []RuntimeStatus{}
	for _, kind := range knownRuntimeTypes {
		status := RuntimeStatus{Type: kind, Available: true}
		if warm, ok := m.runtimes[kind].(*runtimes.WarmRuntime); ok {
			status.WarmPools = warm.Status()
		}
		if err := m.CheckRuntime(ctx, kind); err != nil {
			status.Available = false
			status.Reason = err.Error()
		}
		result = append(result, status)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Type < result[j].Type })
	return result
}
