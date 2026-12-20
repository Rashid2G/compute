// Package sandbox provides a runtime-agnostic orchestration service over a
// runtime.Registry with per-sandbox locking, capability gating, and lifecycle hooks.
package sandbox

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/runtime"
)

// Hooks defines optional callbacks invoked by Service around lifecycle transitions and errors.
type Hooks struct {
	OnStateChange func(ctx context.Context, sandboxID string, kind runtime.Kind, state runtime.RuntimeState)
	OnError       func(ctx context.Context, sandboxID string, op string, err error)
}

// Option configures a Service.
type Option func(*Service)

// WithHooks attaches lifecycle and error callbacks to a Service.
func WithHooks(hooks Hooks) Option {
	return func(s *Service) {
		s.hooks = hooks
	}
}

type sandboxLock struct {
	mu   sync.Mutex
	refs int
}

// Service coordinates sandbox lifecycle operations across registered runtime drivers.
type Service struct {
	registry *runtime.Registry
	hooks    Hooks

	locksMu sync.Mutex
	locks   map[string]*sandboxLock
}

// NewService constructs a Service backed by registry.
func NewService(registry *runtime.Registry, opts ...Option) *Service {
	if registry == nil {
		registry = runtime.NewRegistry()
	}
	s := &Service{
		registry: registry,
		locks:    make(map[string]*sandboxLock),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// ProbeCapabilities probes all registered runtime drivers and returns their capabilities.
func (s *Service) ProbeCapabilities(ctx context.Context) map[runtime.Kind]runtime.Capabilities {
	return s.registry.ProbeAll(ctx)
}

// DefaultKind returns the preferred available runtime kind from the underlying registry.
func (s *Service) DefaultKind(ctx context.Context) runtime.Kind {
	return s.registry.DefaultKind(ctx)
}

// Prepare validates the runtime kind, locks spec.ID, and prepares runtime artifacts.
func (s *Service) Prepare(ctx context.Context, spec runtime.SandboxSpec) (*runtime.PreparedSandbox, error) {
	if spec.ID == "" {
		err := fmt.Errorf("%w: sandbox id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, spec.ID, "prepare", err)
		return nil, err
	}

	kind := spec.Kind
	if kind == "" {
		kind = s.registry.DefaultKind(ctx)
	}
	d, err := s.registry.Get(kind)
	if err != nil {
		s.emitError(ctx, spec.ID, "prepare", err)
		return nil, err
	}
	spec.Kind = d.Kind()

	unlock := s.lockSandbox(spec.ID)
	defer unlock()

	prep, err := d.Prepare(ctx, spec)
	if err != nil {
		s.emitError(ctx, spec.ID, "prepare", err)
		return nil, err
	}
	return prep, nil
}

// Start locks prep.ID and launches the prepared sandbox on its registered driver.
func (s *Service) Start(ctx context.Context, prep *runtime.PreparedSandbox, net *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if prep == nil || prep.ID == "" {
		err := fmt.Errorf("%w: prepared sandbox with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "start", err)
		return runtime.RuntimeHandle{}, err
	}

	d, err := s.registry.Get(prep.Kind)
	if err != nil {
		s.emitError(ctx, prep.ID, "start", err)
		return runtime.RuntimeHandle{}, err
	}

	unlock := s.lockSandbox(prep.ID)
	defer unlock()

	handle, err := d.Start(ctx, prep, net)
	if err != nil {
		s.emitError(ctx, prep.ID, "start", err)
		return runtime.RuntimeHandle{}, err
	}
	s.emitState(ctx, prep.ID, d.Kind(), runtime.NewRuntimeState(runtime.StateRunning, handle.PID, "started"))
	return handle, nil
}

// Stop locks inst.ID and stops the running sandbox.
func (s *Service) Stop(ctx context.Context, inst *runtime.SandboxInstance, timeout time.Duration) error {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "stop", err)
		return err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		s.emitError(ctx, inst.ID, "stop", err)
		return err
	}

	unlock := s.lockSandbox(inst.ID)
	defer unlock()

	if err := d.Stop(ctx, inst, timeout); err != nil {
		s.emitError(ctx, inst.ID, "stop", err)
		return err
	}
	s.emitState(ctx, inst.ID, d.Kind(), runtime.NewRuntimeState(runtime.StateStopped, 0, "stopped"))
	return nil
}

// Delete locks inst.ID and removes the sandbox and its runtime resources.
func (s *Service) Delete(ctx context.Context, inst *runtime.SandboxInstance) error {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "delete", err)
		return err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		s.emitError(ctx, inst.ID, "delete", err)
		return err
	}

	unlock := s.lockSandbox(inst.ID)
	defer unlock()

	if err := d.Delete(ctx, inst); err != nil {
		s.emitError(ctx, inst.ID, "delete", err)
		return err
	}
	s.emitState(ctx, inst.ID, d.Kind(), runtime.NewRuntimeState(runtime.StateStopped, 0, "deleted"))
	return nil
}

// Status reports the current runtime state for inst.
func (s *Service) Status(ctx context.Context, inst *runtime.SandboxInstance) (runtime.RuntimeState, error) {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, err.Error()), err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, err.Error()), err
	}
	return d.Status(ctx, inst)
}

// Exec executes a command inside inst without holding the lifecycle mutex so
// concurrent commands and Stop/Cancel operations do not deadlock.
func (s *Service) Exec(ctx context.Context, inst *runtime.SandboxInstance, req runtime.ExecRequest) (runtime.ExecResult, error) {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "exec", err)
		return runtime.ExecResult{}, err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		s.emitError(ctx, inst.ID, "exec", err)
		return runtime.ExecResult{}, err
	}

	res, err := d.Exec(ctx, inst, req)
	if err != nil {
		s.emitError(ctx, inst.ID, "exec", err)
	}
	return res, err
}

// OpenConsole opens an interactive console stream if supported by the sandbox runtime.
func (s *Service) OpenConsole(ctx context.Context, inst *runtime.SandboxInstance, opts runtime.ConsoleOpts) (io.ReadWriteCloser, error) {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "open_console", err)
		return nil, err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		s.emitError(ctx, inst.ID, "open_console", err)
		return nil, err
	}
	if !d.Probe(ctx).SupportsConsole {
		err := fmt.Errorf("%w: runtime %s does not support interactive console", runtime.ErrUnsupported, d.Kind())
		s.emitError(ctx, inst.ID, "open_console", err)
		return nil, err
	}

	rw, err := d.OpenConsole(ctx, inst, opts)
	if err != nil {
		s.emitError(ctx, inst.ID, "open_console", err)
		return nil, err
	}
	return rw, nil
}

// ExportTemplate exports a stopped sandbox disk/template if supported by its runtime driver.
func (s *Service) ExportTemplate(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.ExportDest) (runtime.ExportResult, error) {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "export_template", err)
		return runtime.ExportResult{}, err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		s.emitError(ctx, inst.ID, "export_template", err)
		return runtime.ExportResult{}, err
	}
	if !d.Probe(ctx).SupportsDiskExport {
		err := fmt.Errorf("%w: runtime %s does not support disk export", runtime.ErrUnsupported, d.Kind())
		s.emitError(ctx, inst.ID, "export_template", err)
		return runtime.ExportResult{}, err
	}

	unlock := s.lockSandbox(inst.ID)
	defer unlock()

	res, err := d.ExportTemplate(ctx, inst, dest)
	if err != nil {
		s.emitError(ctx, inst.ID, "export_template", err)
		return runtime.ExportResult{}, err
	}
	return res, nil
}

// Suspend snapshots and pauses a sandbox, returning runtime.ErrUnsupported when the
// runtime's capabilities do not advertise SupportsSuspend.
func (s *Service) Suspend(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.SuspendDest) (runtime.SuspendResult, error) {
	if inst == nil || inst.ID == "" {
		err := fmt.Errorf("%w: sandbox instance with id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, "", "suspend", err)
		return runtime.SuspendResult{}, err
	}

	d, err := s.registry.Get(inst.Kind)
	if err != nil {
		s.emitError(ctx, inst.ID, "suspend", err)
		return runtime.SuspendResult{}, err
	}
	if !d.Probe(ctx).SupportsSuspend {
		err := fmt.Errorf("%w: runtime %s does not support suspend", runtime.ErrUnsupported, d.Kind())
		s.emitError(ctx, inst.ID, "suspend", err)
		return runtime.SuspendResult{}, err
	}

	unlock := s.lockSandbox(inst.ID)
	defer unlock()

	res, err := d.Suspend(ctx, inst, dest)
	if err != nil {
		s.emitError(ctx, inst.ID, "suspend", err)
		return runtime.SuspendResult{}, err
	}
	s.emitState(ctx, inst.ID, d.Kind(), runtime.NewRuntimeState(runtime.StatePaused, inst.Handle.PID, "suspended"))
	return res, nil
}

// Resume restores a suspended sandbox, returning runtime.ErrUnsupported when the
// runtime's capabilities do not advertise SupportsSuspend.
func (s *Service) Resume(ctx context.Context, spec runtime.SandboxSpec, src runtime.SuspendDest, net *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if spec.ID == "" {
		err := fmt.Errorf("%w: sandbox id is required", runtime.ErrInvalidSpec)
		s.emitError(ctx, spec.ID, "resume", err)
		return runtime.RuntimeHandle{}, err
	}

	kind := spec.Kind
	if kind == "" {
		kind = s.registry.DefaultKind(ctx)
	}
	d, err := s.registry.Get(kind)
	if err != nil {
		s.emitError(ctx, spec.ID, "resume", err)
		return runtime.RuntimeHandle{}, err
	}
	if !d.Probe(ctx).SupportsSuspend {
		err := fmt.Errorf("%w: runtime %s does not support resume", runtime.ErrUnsupported, d.Kind())
		s.emitError(ctx, spec.ID, "resume", err)
		return runtime.RuntimeHandle{}, err
	}
	spec.Kind = d.Kind()

	unlock := s.lockSandbox(spec.ID)
	defer unlock()

	handle, err := d.Resume(ctx, spec, src, net)
	if err != nil {
		s.emitError(ctx, spec.ID, "resume", err)
		return runtime.RuntimeHandle{}, err
	}
	s.emitState(ctx, spec.ID, d.Kind(), runtime.NewRuntimeState(runtime.StateRunning, handle.PID, "resumed"))
	return handle, nil
}

// Reconcile groups known sandboxes by runtime kind and dispatches each group to its driver.
func (s *Service) Reconcile(ctx context.Context, known []runtime.SandboxInstance) ([]runtime.ReconcileEvent, error) {
	grouped := make(map[runtime.Kind][]runtime.SandboxInstance)
	var order []runtime.Kind

	for _, inst := range known {
		kind, err := runtime.NormalizeKind(string(inst.Kind))
		if err != nil {
			kind = inst.Kind
		}
		if _, exists := grouped[kind]; !exists {
			order = append(order, kind)
		}
		grouped[kind] = append(grouped[kind], inst)
	}

	var allEvents []runtime.ReconcileEvent
	var firstErr error
	for _, kind := range order {
		group := grouped[kind]
		d, err := s.registry.Get(kind)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			for _, inst := range group {
				allEvents = append(allEvents, runtime.ReconcileEvent{
					SandboxID: inst.ID,
					Kind:      kind,
					State:     runtime.NewRuntimeState(runtime.StateUnknown, inst.Handle.PID, err.Error()),
					Action:    "investigate",
					Detail:    err.Error(),
					Err:       err,
				})
			}
			continue
		}

		events, err := d.Reconcile(ctx, group)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		allEvents = append(allEvents, events...)
	}
	return allEvents, firstErr
}

func (s *Service) lockSandbox(id string) func() {
	s.locksMu.Lock()
	entry, ok := s.locks[id]
	if !ok {
		entry = &sandboxLock{}
		s.locks[id] = entry
	}
	entry.refs++
	s.locksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		s.locksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(s.locks, id)
		}
		s.locksMu.Unlock()
	}
}

func (s *Service) emitState(ctx context.Context, id string, kind runtime.Kind, state runtime.RuntimeState) {
	if s.hooks.OnStateChange != nil {
		s.hooks.OnStateChange(ctx, id, kind, state)
	}
}

func (s *Service) emitError(ctx context.Context, id, op string, err error) {
	if s.hooks.OnError != nil {
		s.hooks.OnError(ctx, id, op, err)
	}
}
