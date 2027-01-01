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

	// FinalizerJobCleanup ensures ephemeral sandboxes and in-flight execs are torn down
	// when a Job is deleted.
	FinalizerJobCleanup = "compute.io/job-cleanup"

	// Job lifecycle phases.
	PhasePending   = "Pending"
	PhaseRunning   = "Running"
	PhaseSucceeded = "Succeeded"
	PhaseFailed    = "Failed"
)

// ExecFunc executes a command inside a running sandbox on nodeID and returns
// its exit code, stdout, stderr, and any transport/execution error.
type ExecFunc func(ctx context.Context, nodeID, sandboxID string, cmd []string, env map[string]string, timeout time.Duration) (exitCode int, stdout, stderr []byte, err error)

// ExportArtifactFunc exports a completed job sandbox into a real content-addressed Artifact
// (with non-empty Digest and SizeBytes) before the ephemeral sandbox is deleted.
type ExportArtifactFunc func(ctx context.Context, job *model.Job, sbx *model.Sandbox) (*model.Artifact, error)

// Options configures optional behavior on the Job Controller.
type Options struct {
	ExecFunc           ExecFunc
	ExportArtifactFunc ExportArtifactFunc
}

// Controller watches Job and Sandbox objects, spawns ephemeral Sandboxes for
// pending Jobs, handles retries/timeouts, and finalizes output Artifacts.
type Controller struct {
	deps               reconcile.Deps
	queue              *store.WorkQueue[string]
	execFunc           ExecFunc
	exportArtifactFunc ExportArtifactFunc

	runCtxMu sync.RWMutex
	runCtx   context.Context

	inFlightMu sync.Mutex
	inFlight   map[string]context.CancelFunc
	execWG     sync.WaitGroup
}

// New constructs a Job controller.
func New(deps reconcile.Deps, opts ...Options) *Controller {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}
	return &Controller{
		deps:               deps,
		queue:              store.NewWorkQueue[string](),
		execFunc:           opt.ExecFunc,
		exportArtifactFunc: opt.ExportArtifactFunc,
		inFlight:           make(map[string]context.CancelFunc),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Jobs and Sandboxes and reconciles queued Job IDs.
func (c *Controller) Run(ctx context.Context) error {
	c.runCtxMu.Lock()
	c.runCtx = ctx
	c.runCtxMu.Unlock()
	defer func() {
		c.queue.ShutDown()
		c.cancelAllInFlight()
		c.execWG.Wait()
	}()

	rv, err := c.resync(ctx)
	if err != nil {
		if reconcile.IsContextDone(ctx, err) {
			return nil
		}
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

	if err := g.Wait(); err != nil && !reconcile.IsContextDone(ctx, err) {
		return err
	}
	return nil
}

func (c *Controller) cancelAllInFlight() {
	c.inFlightMu.Lock()
	for id, cancel := range c.inFlight {
		if cancel != nil {
			cancel()
		}
		delete(c.inFlight, id)
	}
	c.inFlightMu.Unlock()
}

func (c *Controller) cancelInFlight(sandboxID string) {
	c.inFlightMu.Lock()
	if cancel, ok := c.inFlight[sandboxID]; ok && cancel != nil {
		cancel()
	}
	c.inFlightMu.Unlock()
}

func (c *Controller) resync(ctx context.Context) (int64, error) {
	jobs, rv, err := store.ListTyped[model.Job](ctx, c.deps.Store, model.KindJob, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list jobs: %w", err)
	}
	for _, j := range jobs {
		if j.IsDeleting() || (j.Status.Phase != PhaseSucceeded && j.Status.Phase != PhaseFailed) {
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

	if job.IsDeleting() {
		return c.reconcileDeleting(ctx, &job)
	}
	if job.Status.Phase == PhaseSucceeded || job.Status.Phase == PhaseFailed {
		return nil
	}

	rv := job.ResourceVersion
	if !job.HasFinalizer(FinalizerJobCleanup) {
		newRV, err := c.deps.Store.UpdateMeta(ctx, model.KindJob, job.ID, rv, func(meta *model.ObjectMeta) error {
			meta.AddFinalizer(FinalizerJobCleanup)
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
		rv = newRV
		job.ResourceVersion = newRV
		job.AddFinalizer(FinalizerJobCleanup)
	}

	now := c.deps.NowTime()

	// Enforce job timeout even when active sandbox is missing or still scheduling.
	if job.Spec.TimeoutSec > 0 && job.Status.StartedAt != nil {
		deadline := job.Status.StartedAt.Add(time.Duration(job.Spec.TimeoutSec) * time.Second)
		if !now.Before(deadline) {
			activeID := job.Status.ActiveSandboxID
			if activeID != "" {
				c.cancelInFlight(activeID)
			}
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
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
			if err != nil {
				if errors.Is(err, store.ErrConflict) {
					c.deps.RecordOCCConflict(model.KindJob)
				}
				return err
			}
			if activeID != "" {
				_ = c.deleteSandboxIfExists(ctx, activeID)
			}
			return nil
		}
		c.queue.AddAfter(job.ID, deadline.Sub(now))
	}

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

	// No active sandbox yet (initial run or retry): adopt an orphaned attempt sandbox
	// if a prior reconcile created one before hitting an OCC conflict, else spawn one.
	if !hasActive {
		attempt := job.Status.Attempts + 1
		var newSbx *model.Sandbox
		existing, _, listErr := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
			TenantID:      job.TenantID,
			LabelSelector: map[string]string{LabelJobID: job.ID},
		})
		if listErr != nil {
			return listErr
		}
		for i := range existing {
			if !existing[i].IsDeleting() {
				cp := existing[i]
				newSbx = &cp
				break
			}
		}
		if newSbx == nil {
			var err error
			newSbx, err = c.createAttemptSandbox(ctx, &job, attempt)
			if err != nil {
				return err
			}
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
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindJob)
		}
		if err == nil && job.Spec.TimeoutSec > 0 {
			c.queue.AddAfter(job.ID, time.Duration(job.Spec.TimeoutSec)*time.Second)
		}
		return err
	}

	// React to terminal sandbox phases.
	switch sbx.Status.Phase {
	case PhaseSucceeded:
		exitCode := parseExitCode(sbx.Annotations, 0)
		status := job.Status
		status.ExitCode = &exitCode

		if job.Spec.OutputArtifact != nil && status.ArtifactID == "" {
			// Check idempotently if an output artifact was already created for this job.
			existingArts, _, aErr := store.ListTyped[model.Artifact](ctx, c.deps.Store, model.KindArtifact, store.ListFilter{
				TenantID:      job.TenantID,
				LabelSelector: map[string]string{LabelJobID: job.ID},
			})
			if aErr != nil {
				return aErr
			}
			if len(existingArts) > 0 && existingArts[0].Spec.Digest != "" {
				status.ArtifactID = existingArts[0].ID
			} else if c.exportArtifactFunc == nil {
				// Never fabricate a fake Ready artifact with empty digest/0 bytes.
				return c.failJobWithReason(ctx, &job, rv, sbx.ID, &exitCode, "ArtifactExportUnsupported", "job requested output_artifact but artifact export is not configured")
			} else {
				art, expErr := c.exportArtifactFunc(ctx, &job, &sbx)
				if expErr != nil {
					return c.failJobWithReason(ctx, &job, rv, sbx.ID, &exitCode, "ArtifactExportFailed", fmt.Sprintf("export output artifact: %v", expErr))
				}
				if art == nil || art.ID == "" || art.Spec.Digest == "" {
					return c.failJobWithReason(ctx, &job, rv, sbx.ID, &exitCode, "ArtifactExportInvalid", "exported artifact missing id or sha256 digest")
				}
				status.ArtifactID = art.ID
			}
		}

		// Commit terminal Job status BEFORE deleting the attempt sandbox so an OCC conflict
		// never loses the sandbox and spawns a duplicate attempt.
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
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
		_ = c.deleteSandboxIfExists(ctx, sbx.ID)
		return nil

	case PhaseFailed:
		exitCode := parseExitCode(sbx.Annotations, 1)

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
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
			if err != nil {
				if errors.Is(err, store.ErrConflict) {
					c.deps.RecordOCCConflict(model.KindJob)
				}
				return err
			}
			_ = c.deleteSandboxIfExists(ctx, sbx.ID)
			backoff := time.Second << min(status.Attempts-1, 5)
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			c.queue.AddAfter(job.ID, backoff)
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
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
		_ = c.deleteSandboxIfExists(ctx, sbx.ID)
		return nil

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
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
		return nil
	}
}

func (c *Controller) failJobWithReason(ctx context.Context, job *model.Job, rv int64, sbxID string, exitCode *int, reason, message string) error {
	now := c.deps.NowTime()
	status := job.Status
	status.Phase = PhaseFailed
	status.ActiveSandboxID = ""
	status.ExitCode = exitCode
	t := now
	status.FinishedAt = &t
	model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Complete",
		Status:             model.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: job.Generation,
		LastTransitionTime: now,
	})
	_, err := c.deps.Store.UpdateStatus(ctx, model.KindJob, job.ID, rv, status, status.Phase)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindJob)
		}
		return err
	}
	if sbxID != "" {
		_ = c.deleteSandboxIfExists(ctx, sbxID)
	}
	return nil
}

func (c *Controller) reconcileDeleting(ctx context.Context, job *model.Job) error {
	// Cancel any in-flight exec and delete all child sandboxes owned by this job.
	if job.Status.ActiveSandboxID != "" {
		c.cancelInFlight(job.Status.ActiveSandboxID)
		if err := c.deleteSandboxIfExists(ctx, job.Status.ActiveSandboxID); err != nil {
			return err
		}
	}
	children, _, err := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
		TenantID:        job.TenantID,
		LabelSelector:   map[string]string{LabelJobID: job.ID},
		IncludeDeleting: true,
	})
	if err != nil {
		return err
	}
	for _, child := range children {
		c.cancelInFlight(child.ID)
		if !child.IsDeleting() {
			if err := c.deleteSandboxIfExists(ctx, child.ID); err != nil {
				return err
			}
		}
	}
	if job.HasFinalizer(FinalizerJobCleanup) {
		if _, err := c.deps.Store.UpdateMeta(ctx, model.KindJob, job.ID, job.ResourceVersion, func(meta *model.ObjectMeta) error {
			meta.RemoveFinalizer(FinalizerJobCleanup)
			return nil
		}); err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindJob)
			}
			return err
		}
	}
	return nil
}

func (c *Controller) launchExec(jobID, nodeID, sandboxID string, cmd []string, env map[string]string, timeout time.Duration) {
	c.runCtxMu.RLock()
	baseCtx := c.runCtx
	c.runCtxMu.RUnlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	var execCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(baseCtx, timeout)
	} else {
		execCtx, cancel = context.WithCancel(baseCtx)
	}

	c.inFlightMu.Lock()
	if _, exists := c.inFlight[sandboxID]; exists {
		c.inFlightMu.Unlock()
		cancel()
		return
	}
	c.inFlight[sandboxID] = cancel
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

	c.execWG.Add(1)
	go func() {
		defer c.execWG.Done()
		defer cancel()
		defer func() {
			c.inFlightMu.Lock()
			delete(c.inFlight, sandboxID)
			c.inFlightMu.Unlock()
		}()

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
			// Atomically persist exit code annotation and terminal phase inside WithTx so a
			// partial UpdateMeta failure cannot leave the job stuck Running.
			txErr := c.deps.Store.WithTx(updateCtx, func(tx *store.Tx) error {
				rv, metaErr := tx.UpdateMeta(updateCtx, model.KindSandbox, sandboxID, cur.ResourceVersion, func(m *model.ObjectMeta) error {
					if m.Annotations == nil {
						m.Annotations = make(map[string]string)
					}
					m.Annotations[AnnotationExitCode] = strconv.Itoa(exitCode)
					return nil
				})
				if metaErr != nil {
					return metaErr
				}
				cur.Status.Phase = targetPhase
				_, stErr := tx.UpdateStatus(updateCtx, model.KindSandbox, sandboxID, rv, cur.Status, targetPhase)
				return stErr
			})
			if errors.Is(txErr, store.ErrConflict) {
				continue
			}
			if txErr != nil {
				return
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
