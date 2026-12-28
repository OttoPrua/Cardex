package sched

import (
	"context"
	"sync"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/runner"
)

type harvestJobMeta struct {
	key, cardID, objID string
}

type inFlightJob struct {
	cancel context.CancelFunc
	meta   harvestJobMeta
}

type mergeJobMeta struct {
	lockKey string
	objID   string
}

type inFlightMergeJob struct {
	cancel context.CancelFunc
	meta   mergeJobMeta
}

type asyncChecks struct {
	runCtx         context.Context
	cancel         context.CancelFunc
	home           string
	harvest, merge chan struct{}
	mu             sync.Mutex
	jobs           map[string]inFlightJob
	mergeJobs      map[string]inFlightMergeJob
	wg             sync.WaitGroup
}

func (r *Runner) enableAsyncChecks(runCtx context.Context, maxHarvest, maxMerge int) {
	if maxHarvest <= 0 {
		maxHarvest = 4
	}
	if maxMerge <= 0 {
		maxMerge = 2
	}
	ctx, cancel := context.WithCancel(runCtx)
	r.async = &asyncChecks{
		runCtx:    ctx,
		cancel:    cancel,
		home:      r.Home,
		harvest:   make(chan struct{}, maxHarvest),
		merge:     make(chan struct{}, maxMerge),
		jobs:      make(map[string]inFlightJob),
		mergeJobs: make(map[string]inFlightMergeJob),
	}
}

func (r *Runner) shutdownAsyncChecks() {
	if r.async != nil {
		r.async.Shutdown()
	}
}

func (a *asyncChecks) SubmitHarvest(key, cardID, objID string, fn func(context.Context)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.jobs[key]; ok || a.runCtx.Err() != nil {
		return false
	}
	select {
	case a.harvest <- struct{}{}:
	default:
		return false
	}
	ctx, cancel := context.WithCancel(a.runCtx)
	a.jobs[key] = inFlightJob{cancel: cancel, meta: harvestJobMeta{key, cardID, objID}}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer func() {
			cancel()
			a.mu.Lock()
			delete(a.jobs, key)
			<-a.harvest
			a.mu.Unlock()
		}()
		ctx := runner.WithCompatibleCredentialEnv(ctx, a.home)
		fn(loop.WithSubscriptionTick(ctx, a.home))
	}()
	return true
}

func (a *asyncChecks) SubmitMerge(lockKey, objID string, fn func(context.Context)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.mergeJobs[lockKey]; ok || a.runCtx.Err() != nil {
		return false
	}
	select {
	case a.merge <- struct{}{}:
	default:
		return false
	}
	ctx, cancel := context.WithCancel(a.runCtx)
	a.mergeJobs[lockKey] = inFlightMergeJob{cancel: cancel, meta: mergeJobMeta{lockKey: lockKey, objID: objID}}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer func() {
			cancel()
			a.mu.Lock()
			delete(a.mergeJobs, lockKey)
			<-a.merge
			a.mu.Unlock()
		}()
		ctx := runner.WithCompatibleCredentialEnv(ctx, a.home)
		fn(loop.WithSubscriptionTick(ctx, a.home))
	}()
	return true
}

func (a *asyncChecks) InFlight(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.jobs[key]
	return ok
}

func (a *asyncChecks) InFlightMerge(lockKey string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.mergeJobs[lockKey]
	return ok
}

// InFlightMergeOwner reports the objective that currently holds lockKey.
// The lock is per (repo, branch), so the owner can be a different objective
// than the one mergeStep is visiting.
func (a *asyncChecks) InFlightMergeOwner(lockKey string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	job, ok := a.mergeJobs[lockKey]
	if !ok {
		return "", false
	}
	return job.meta.objID, true
}

func (a *asyncChecks) Cancel(key string) {
	a.mu.Lock()
	job, ok := a.jobs[key]
	mjob, mok := a.mergeJobs[key]
	a.mu.Unlock()
	if ok {
		job.cancel()
	}
	if mok {
		mjob.cancel()
	}
}

func (a *asyncChecks) SnapshotHarvestJobs() []harvestJobMeta {
	a.mu.Lock()
	defer a.mu.Unlock()
	jobs := make([]harvestJobMeta, 0, len(a.jobs))
	for _, job := range a.jobs {
		jobs = append(jobs, job.meta)
	}
	return jobs
}

func (a *asyncChecks) SnapshotMergeJobs() []mergeJobMeta {
	a.mu.Lock()
	defer a.mu.Unlock()
	jobs := make([]mergeJobMeta, 0, len(a.mergeJobs))
	for _, job := range a.mergeJobs {
		jobs = append(jobs, job.meta)
	}
	return jobs
}

func (a *asyncChecks) Shutdown() {
	// Serialize cancellation with admission so no Add can race Wait.
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	a.wg.Wait()
}
