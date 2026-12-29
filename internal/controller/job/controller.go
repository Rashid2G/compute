package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// ControllerName identifies the job controller in logs and metrics.
	ControllerName = "job"

	// LabelJobID links an ephemeral Sandbox back to its owning Job.
	LabelJobID = "compute.io/job-id"

	// Annotations passed to ephemeral Job sandboxes.
	AnnotationJobCommand = "compute.io/job-command"
	AnnotationJobEnv     = "compute.io/job-env"
	AnnotationExitCode   = "compute.io/exit-code"

	// Job lifecycle phases.
	PhasePending   = "Pending"
	PhaseRunning   = "Running"
	PhaseSucceeded = "Succeeded"
	PhaseFailed    = "Failed"
)

// ExecFunc executes a command inside a running sandbox on nodeID and returns
// its exit code, stdout, stderr, and any transport/execution error.
type ExecFunc func(ctx context.Context, nodeID, sandboxID string, cmd []string, env map[string]string, timeout time.Duration) (exitCode int, stdout, stderr []byte, err error)

// Options configures optional behavior on the Job Controller.
type Options struct {
	ExecFunc ExecFunc
}

// Controller watches Job and Sandbox objects, spawns ephemeral Sandboxes for
// pending Jobs, handles retries/timeouts, and finalizes output Artifacts.
type Controller struct {
	deps     reconcile.Deps
	queue    *store.WorkQueue[string]
	execFunc ExecFunc

	runCtxMu sync.RWMutex
	runCtx   context.Context

	inFlightMu sync.Mutex
	inFlight   map[string]struct{}
}

// New constructs a Job controller.
func New(deps reconcile.Deps, opts ...Options) *Controller {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}
	return &Controller{
		deps:     deps,
		queue:    store.NewWorkQueue[string](),
		execFunc: opt.ExecFunc,
		inFlight: make(map[string]struct{}),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Jobs and Sandboxes and reconciles queued Job IDs.
func (c *Controller) Run(ctx context.Context) error {
	c.runCtxMu.Lock()
	c.runCtx = ctx
	c.runCtxMu.Unlock()
	defer c.queue.ShutDown()

	rv, err := c.resync(ctx)
	if err != nil {
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindJob, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add(ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindSandbox, rv, func(ev model.WatchEvent) {
			var sbx model.Sandbox
			if len(ev.Object) > 0 && json.Unmarshal(ev.Object, &sbx) == nil {
				if jobID := sbx.Labels[LabelJobID]; jobID != "" {
					c.queue.Add(jobID)
				}
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.ReconcileLoop(gctx, c.deps, ControllerName, c.queue, c.Reconcile)
	})

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (c *Controller) resync(ctx context.Context) (int64, error) {
	jobs, rv, err := store.ListTyped[model.Job](ctx, c.deps.Store, model.KindJob, store.ListFilter{})
	if err != nil {
		return 0, fmt.Errorf("list jobs: %w", err)
	}
	for _, j := range jobs {
		if j.Status.Phase != PhaseSucceeded && j.Status.Phase != PhaseFailed {
			c.queue.Add(j.ID)
		}
	}
	return rv, nil
}

// Reconcile drives a single Job toward completion by managing its ephemeral Sandbox.
func (c *Controller) Reconcile(ctx context.Context, jobID string) error {
	var job model.Job
	if err := c.deps.Store.Get(ctx, model.KindJob, jobID, &job); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if job.IsDeleting() || job.Status.Phase == PhaseSucceeded || job.Status.Phase == PhaseFailed {
		return nil
	}

	now := c.deps.NowTime()

	// Check if there is an active sandbox referenced by this job.
	var sbx model.Sandbox
	hasActive := false
	if job.Status.ActiveSandboxID != "" {
		err := c.deps.Store.Get(ctx, model.KindSandbox, job.Status.ActiveSandboxID, &sbx)
		if err == nil {
			hasActive = true
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}

	// No active sandbox yet (initial run or retry): spawn a new ephemeral Sandbox.
	if !hasActive {
		attempt := job.Status.Attempts + 1
		newSbx, err := c.createAttemptSandbox(ctx, &job, attempt)
		if err != nil {
			return err
		}

		status := job.Status
		status.Phase = PhaseRunning
		status.Attempts = attempt
		status.ActiveSandboxID = newSbx.ID
		if status.StartedAt == nil {
			t := now
			status.StartedAt = &t
		}
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Running",
			Status:             model.ConditionTrue,
			Reason:             "SandboxCreated",
			Message:            fmt.Sprintf("attempt %d running in sandbox %s", attempt, newSbx.ID),
			ObservedGeneration: job.Generation,
			LastTransitionTime: now,
		})
		_, err = c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, job.ResourceVersion, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindJob)
		}
		if err == nil && job.Spec.TimeoutSec > 0 {
			c.queue.AddAfter(job.ID, time.Duration(job.Spec.TimeoutSec)*time.Second)
		}
		return err
	}

	// Enforce job timeout.
	if job.Spec.TimeoutSec > 0 && job.Status.StartedAt != nil {
		deadline := job.Status.StartedAt.Add(time.Duration(job.Spec.TimeoutSec) * time.Second)
		if !now.Before(deadline) {
			_ = c.deleteSandboxIfExists(ctx, sbx.ID)
			status := job.Status
			status.Phase = PhaseFailed
			status.ActiveSandboxID = ""
			t := now
			status.FinishedAt = &t
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Complete",
				Status:             model.ConditionFalse,
				Reason:             "TimedOut",
				Message:            fmt.Sprintf("job exceeded timeout of %ds", job.Spec.TimeoutSec),
				ObservedGeneration: job.Generation,
				LastTransitionTime: now,
			})
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, job.ResourceVersion, status, status.Phase)
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
		c.queue.AddAfter(job.ID, deadline.Sub(now))
	}

	// React to terminal sandbox phases.
	switch sbx.Status.Phase {
	case PhaseSucceeded:
		exitCode := parseExitCode(sbx.Annotations, 0)
		status := job.Status
		status.ExitCode = &exitCode

		if job.Spec.OutputArtifact != nil && status.ArtifactID == "" {
			art := &model.Artifact{
				ObjectMeta: model.ObjectMeta{
					Name:     job.Spec.OutputArtifact.Name,
					TenantID: job.TenantID,
					Labels: map[string]string{
						LabelJobID: job.ID,
					},
				},
				Spec: model.ArtifactSpec{
					Kind:       job.Spec.OutputArtifact.Kind,
					Arch:       job.Spec.OutputArtifact.Arch,
					Visibility: job.Spec.OutputArtifact.Visibility,
					BuildJobID: job.ID,
				},
				Status: model.ArtifactStatus{
					Phase: "Ready",
				},
			}
			if err := c.deps.Store.Create(ctx, model.KindArtifact, art); err != nil {
				return fmt.Errorf("create output artifact: %w", err)
			}
			status.ArtifactID = art.ID
		}

		_ = c.deleteSandboxIfExists(ctx, sbx.ID)

		status.Phase = PhaseSucceeded
		status.ActiveSandboxID = ""
		t := now
		status.FinishedAt = &t
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Complete",
			Status:             model.ConditionTrue,
			Reason:             "Succeeded",
			Message:            "job completed successfully",
			ObservedGeneration: job.Generation,
			LastTransitionTime: now,
		})
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, job.ResourceVersion, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindJob)
		}
		return err

	case PhaseFailed:
		exitCode := parseExitCode(sbx.Annotations, 1)
		_ = c.deleteSandboxIfExists(ctx, sbx.ID)

		status := job.Status
		status.ActiveSandboxID = ""
		status.ExitCode = &exitCode

		maxAttempts := 1 + job.Spec.Retries
		if status.Attempts < maxAttempts {
			status.Phase = PhasePending
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Retrying",
				Status:             model.ConditionTrue,
				Reason:             "SandboxFailed",
				Message:            fmt.Sprintf("attempt %d/%d failed, retrying", status.Attempts, maxAttempts),
				ObservedGeneration: job.Generation,
				LastTransitionTime: now,
			})
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, job.ResourceVersion, status, status.Phase)
			if err != nil {
				if errors.Is(err, store.ErrConflict) {
					c.deps.RecordOCCConflict(model.KindJob)
				}
				return err
			}
			c.queue.Add(job.ID)
			return nil
		}

		status.Phase = PhaseFailed
		t := now
		status.FinishedAt = &t
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Complete",
			Status:             model.ConditionFalse,
			Reason:             "Failed",
			Message:            fmt.Sprintf("job failed after %d attempt(s)", status.Attempts),
			ObservedGeneration: job.Generation,
			LastTransitionTime: now,
		})
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, job.ResourceVersion, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindJob)
		}
		return err

	default:
		if sbx.Status.Phase == PhaseRunning && c.execFunc != nil && sbx.Binding != nil && sbx.Binding.NodeID != "" && len(job.Spec.Command) > 0 {
			if sbx.Annotations == nil || sbx.Annotations[AnnotationExitCode] == "" {
				var remaining time.Duration
				if job.Spec.TimeoutSec > 0 {
					if job.Status.StartedAt != nil {
						remaining = job.Status.StartedAt.Add(time.Duration(job.Spec.TimeoutSec) * time.Second).Sub(now)
						if remaining <= 0 {
							remaining = time.Millisecond
						}
					} else {
						remaining = time.Duration(job.Spec.TimeoutSec) * time.Second
					}
				}
				c.launchExec(job.ID, sbx.Binding.NodeID, sbx.ID, job.Spec.Command, job.Spec.Env, remaining)
			}
		}
		if job.Status.Phase != PhaseRunning {
			status := job.Status
			status.Phase = PhaseRunning
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, job.ResourceVersion, status, status.Phase)
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
		return nil
	}
}

func (c *Controller) launchExec(jobID, nodeID, sandboxID string, cmd []string, env map[string]string, timeout time.Duration) {
	c.inFlightMu.Lock()
	if _, exists := c.inFlight[sandboxID]; exists {
		c.inFlightMu.Unlock()
		return
	}
	c.inFlight[sandboxID] = struct{}{}
	c.inFlightMu.Unlock()

	cmdCopy := make([]string, len(cmd))
	copy(cmdCopy, cmd)
	var envCopy map[string]string
	if len(env) > 0 {
		envCopy = make(map[string]string, len(env))
		for k, v := range env {
			envCopy[k] = v
		}
	}

	c.runCtxMu.RLock()
	baseCtx := c.runCtx
	c.runCtxMu.RUnlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	go func() {
		defer func() {
			c.inFlightMu.Lock()
			delete(c.inFlight, sandboxID)
			c.inFlightMu.Unlock()
		}()

		execCtx := baseCtx
		var cancel context.CancelFunc
		if timeout > 0 {
			execCtx, cancel = context.WithTimeout(baseCtx, timeout)
			defer cancel()
		}

		exitCode, _, _, err := c.execFunc(execCtx, nodeID, sandboxID, cmdCopy, envCopy, timeout)
		if err != nil && exitCode == 0 {
			exitCode = 1
		}

		targetPhase := PhaseSucceeded
		if err != nil || exitCode != 0 {
			targetPhase = PhaseFailed
		}

		updateCtx, updateCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer updateCancel()

		for attempt := 0; attempt < 5; attempt++ {
			var cur model.Sandbox
			if getErr := c.deps.Store.Get(updateCtx, model.KindSandbox, sandboxID, &cur); getErr != nil {
				if errors.Is(getErr, store.ErrNotFound) {
					c.queue.Add(jobID)
					return
				}
				return
			}
			rv, metaErr := c.deps.Store.UpdateMeta(updateCtx, model.KindSandbox, sandboxID, cur.ResourceVersion, func(m *model.ObjectMeta) error {
				if m.Annotations == nil {
					m.Annotations = make(map[string]string)
				}
				m.Annotations[AnnotationExitCode] = strconv.Itoa(exitCode)
				return nil
			})
			if errors.Is(metaErr, store.ErrConflict) {
				continue
			}
			if metaErr != nil {
				return
			}
			cur.Status.Phase = targetPhase
			if _, stErr := c.deps.Store.UpdateStatus(updateCtx, model.KindSandbox, sandboxID, rv, cur.Status, targetPhase); errors.Is(stErr, store.ErrConflict) {
				continue
			}
			c.queue.Add(jobID)
			return
		}
	}()
}

func (c *Controller) createAttemptSandbox(ctx context.Context, job *model.Job, attempt int) (*model.Sandbox, error) {
	labels := make(map[string]string, len(job.Labels)+1)
	for k, v := range job.Labels {
		labels[k] = v
	}
	labels[LabelJobID] = job.ID

	annotations := make(map[string]string)
	if len(job.Spec.Command) > 0 {
		if b, err := json.Marshal(job.Spec.Command); err == nil {
			annotations[AnnotationJobCommand] = string(b)
		}
	}
	if len(job.Spec.Env) > 0 {
		if b, err := json.Marshal(job.Spec.Env); err == nil {
			annotations[AnnotationJobEnv] = string(b)
		}
	}

	spec := job.Spec.Template
	if spec.DesiredState == "" {
		spec.DesiredState = model.DesiredStateRunning
	}
	if spec.RestartPolicy == "" {
		spec.RestartPolicy = "Never"
	}

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			Name:        fmt.Sprintf("%s-attempt-%d", job.Name, attempt),
			TenantID:    job.TenantID,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: spec,
		Status: model.SandboxStatus{
			Phase: PhasePending,
		},
	}
	if err := c.deps.Store.Create(ctx, model.KindSandbox, sbx); err != nil {
		return nil, fmt.Errorf("create job sandbox: %w", err)
	}
	return sbx, nil
}

func (c *Controller) deleteSandboxIfExists(ctx context.Context, id string) error {
	_, err := c.deps.Store.Delete(ctx, model.KindSandbox, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func parseExitCode(ann map[string]string, fallback int) int {
	if ann == nil {
		return fallback
	}
	raw, ok := ann[AnnotationExitCode]
	if !ok || raw == "" {
		return fallback
	}
	code, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return code
}
