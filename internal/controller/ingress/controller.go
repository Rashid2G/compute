package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// ControllerName identifies the ingress controller in logs and metrics.
	ControllerName = "ingress"

	// Ingress/PortForward lifecycle phases.
	PhaseActive  = "Active"
	PhasePending = "Pending"
	PhaseInvalid = "Invalid"
)

// Options configures optional behavior for the Ingress reconcile.
type Options struct {
	BaseDomain string
}

// Controller watches IngressRoute, PortForward, and Sandbox objects.
// It validates ownership/hostnames, computes IngressRoute.Status.URL and Phase,
// and cleans up orphaned routes/port-forwards when a Sandbox is deleted.
type Controller struct {
	deps  reconcile.Deps
	opts  Options
	queue *store.WorkQueue[string]
}

// New constructs an Ingress reconcile.
func New(deps reconcile.Deps, opts Options) *Controller {
	return &Controller{
		deps:  deps,
		opts:  opts,
		queue: store.NewWorkQueue[string](),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching IngressRoutes, PortForwards, and Sandboxes.
func (c *Controller) Run(ctx context.Context) error {
	defer c.queue.ShutDown()

	rv, err := c.resync(ctx)
	if err != nil {
		if reconcile.IsContextDone(ctx, err) {
			return nil
		}
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindIngressRoute, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add("ing:" + ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindPortForward, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add("pfd:" + ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindSandbox, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" {
				c.queue.Add("sbx:" + ev.ObjectID)
				return
			}
			var sbx model.Sandbox
			if len(ev.Object) > 0 && json.Unmarshal(ev.Object, &sbx) == nil && sbx.ID != "" {
				c.queue.Add("sbx:" + sbx.ID)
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

func (c *Controller) resync(ctx context.Context) (int64, error) {
	ings, rv, err := store.ListTyped[model.IngressRoute](ctx, c.deps.Store, model.KindIngressRoute, store.ListFilter{})
	if err != nil {
		return 0, fmt.Errorf("list ingress routes: %w", err)
	}
	for _, ing := range ings {
		c.queue.Add("ing:" + ing.ID)
	}
	pfds, _, err := store.ListTyped[model.PortForward](ctx, c.deps.Store, model.KindPortForward, store.ListFilter{})
	if err != nil {
		return 0, fmt.Errorf("list port forwards: %w", err)
	}
	for _, pfd := range pfds {
		c.queue.Add("pfd:" + pfd.ID)
	}
	return rv, nil
}

// Reconcile dispatches prefixed keys ("ing:<id>", "pfd:<id>", "sbx:<id>").
func (c *Controller) Reconcile(ctx context.Context, key string) error {
	switch {
	case strings.HasPrefix(key, "ing:"):
		return c.ReconcileIngressRoute(ctx, strings.TrimPrefix(key, "ing:"))
	case strings.HasPrefix(key, "pfd:"):
		return c.ReconcilePortForward(ctx, strings.TrimPrefix(key, "pfd:"))
	case strings.HasPrefix(key, "sbx:"):
		return c.ReconcileSandbox(ctx, strings.TrimPrefix(key, "sbx:"))
	default:
		return c.ReconcileIngressRoute(ctx, key)
	}
}

// ReconcileSandbox enqueues all IngressRoutes and PortForwards referencing sandboxID.
func (c *Controller) ReconcileSandbox(ctx context.Context, sandboxID string) error {
	ings, _, err := store.ListTyped[model.IngressRoute](ctx, c.deps.Store, model.KindIngressRoute, store.ListFilter{})
	if err != nil {
		return err
	}
	for _, ing := range ings {
		if ing.Spec.SandboxID == sandboxID {
			c.queue.Add("ing:" + ing.ID)
		}
	}
	pfds, _, err := store.ListTyped[model.PortForward](ctx, c.deps.Store, model.KindPortForward, store.ListFilter{})
	if err != nil {
		return err
	}
	for _, pfd := range pfds {
		if pfd.Spec.SandboxID == sandboxID {
			c.queue.Add("pfd:" + pfd.ID)
		}
	}
	return nil
}

// ReconcileIngressRoute validates ownership/hostname, updates Status.URL and Phase,
// and deletes orphaned routes when the target Sandbox is deleted.
func (c *Controller) ReconcileIngressRoute(ctx context.Context, routeID string) error {
	var ing model.IngressRoute
	if err := c.deps.Store.Get(ctx, model.KindIngressRoute, routeID, &ing); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if ing.IsDeleting() {
		return nil
	}

	var sbx model.Sandbox
	if err := c.deps.Store.Get(ctx, model.KindSandbox, ing.Spec.SandboxID, &sbx); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_, derr := c.deps.Store.Delete(ctx, model.KindIngressRoute, ing.ID)
			if errors.Is(derr, store.ErrNotFound) {
				return nil
			}
			return derr
		}
		return err
	}
	if sbx.IsDeleting() {
		_, derr := c.deps.Store.Delete(ctx, model.KindIngressRoute, ing.ID)
		if errors.Is(derr, store.ErrNotFound) {
			return nil
		}
		return derr
	}

	now := c.deps.NowTime()
	status := ing.Status
	statusChanged := false

	// Validate tenant ownership.
	if ing.TenantID != "" && sbx.TenantID != "" && ing.TenantID != sbx.TenantID {
		if status.Phase != PhaseInvalid {
			status.Phase = PhaseInvalid
			statusChanged = true
		}
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Valid",
			Status:             model.ConditionFalse,
			Reason:             "TenantMismatch",
			Message:            "ingress route tenant does not match target sandbox tenant",
			ObservedGeneration: ing.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		if statusChanged {
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindIngressRoute, ing.ID, ing.ResourceVersion, status, status.Phase)
			return err
		}
		return nil
	}

	// Validate hostname (default to <sandbox>.<BaseDomain> if omitted).
	hostname := strings.TrimSpace(ing.Spec.Hostname)
	if hostname == "" && c.opts.BaseDomain != "" && sbx.Name != "" {
		hostname = strings.ToLower(sbx.Name) + "." + strings.TrimPrefix(strings.TrimSpace(c.opts.BaseDomain), ".")
	}
	if !isValidHostname(hostname) {
		if status.Phase != PhaseInvalid {
			status.Phase = PhaseInvalid
			statusChanged = true
		}
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Valid",
			Status:             model.ConditionFalse,
			Reason:             "InvalidHostname",
			Message:            fmt.Sprintf("hostname %q is invalid", ing.Spec.Hostname),
			ObservedGeneration: ing.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		if statusChanged {
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindIngressRoute, ing.ID, ing.ResourceVersion, status, status.Phase)
			return err
		}
		return nil
	}

	pathPrefix := ing.Spec.PathPrefix
	if pathPrefix != "" && !strings.HasPrefix(pathPrefix, "/") {
		pathPrefix = "/" + pathPrefix
	}

	// Enforce cross-tenant hostname + pathPrefix collision detection (oldest route wins).
	allRoutes, _, err := store.ListTyped[model.IngressRoute](ctx, c.deps.Store, model.KindIngressRoute, store.ListFilter{})
	if err != nil {
		return err
	}
	for _, other := range allRoutes {
		if other.ID == ing.ID || other.IsDeleting() || other.Status.Phase == PhaseInvalid {
			continue
		}
		otherHost := strings.TrimSpace(other.Spec.Hostname)
		otherPrefix := other.Spec.PathPrefix
		if otherPrefix != "" && !strings.HasPrefix(otherPrefix, "/") {
			otherPrefix = "/" + otherPrefix
		}
		if strings.EqualFold(otherHost, hostname) && otherPrefix == pathPrefix {
			olderWins := other.CreatedAt.Before(ing.CreatedAt) || (other.CreatedAt.Equal(ing.CreatedAt) && other.ID < ing.ID)
			if olderWins {
				if status.Phase != PhaseInvalid {
					status.Phase = PhaseInvalid
					statusChanged = true
				}
				if model.SetCondition(&status.Conditions, model.Condition{
					Type:               "Valid",
					Status:             model.ConditionFalse,
					Reason:             "HostnameConflict",
					Message:            fmt.Sprintf("hostname %q with path %q is already claimed by route %s", hostname, pathPrefix, other.ID),
					ObservedGeneration: ing.Generation,
					LastTransitionTime: now,
				}) {
					statusChanged = true
				}
				if statusChanged {
					_, err := c.deps.Store.UpdateStatus(ctx, model.KindIngressRoute, ing.ID, ing.ResourceVersion, status, status.Phase)
					return err
				}
				return nil
			}
		}
	}

	scheme := "http"
	if ing.Spec.TLS {
		scheme = "https"
	}
	url := fmt.Sprintf("%s://%s%s", scheme, hostname, pathPrefix)
	if status.URL != url {
		status.URL = url
		statusChanged = true
	}

	desiredPhase := PhasePending
	readyStatus := model.ConditionFalse
	readyReason := "SandboxNotReady"
	if sbx.Status.Phase == "Running" && sbx.Status.Endpoints.OverlayIP != "" {
		desiredPhase = PhaseActive
		readyStatus = model.ConditionTrue
		readyReason = "SandboxRunning"
	}

	if status.Phase != desiredPhase {
		status.Phase = desiredPhase
		statusChanged = true
	}
	if model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Valid",
		Status:             model.ConditionTrue,
		Reason:             "Accepted",
		ObservedGeneration: ing.Generation,
		LastTransitionTime: now,
	}) {
		statusChanged = true
	}
	if model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Ready",
		Status:             readyStatus,
		Reason:             readyReason,
		ObservedGeneration: ing.Generation,
		LastTransitionTime: now,
	}) {
		statusChanged = true
	}

	if statusChanged {
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindIngressRoute, ing.ID, ing.ResourceVersion, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindIngressRoute)
		}
		return err
	}
	return nil
}

// ReconcilePortForward updates PortForward phase/bound address and deletes orphaned
// port-forwards when the target Sandbox is deleted.
func (c *Controller) ReconcilePortForward(ctx context.Context, pfdID string) error {
	var pfd model.PortForward
	if err := c.deps.Store.Get(ctx, model.KindPortForward, pfdID, &pfd); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if pfd.IsDeleting() {
		return nil
	}

	var sbx model.Sandbox
	if err := c.deps.Store.Get(ctx, model.KindSandbox, pfd.Spec.SandboxID, &sbx); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_, derr := c.deps.Store.Delete(ctx, model.KindPortForward, pfd.ID)
			if errors.Is(derr, store.ErrNotFound) {
				return nil
			}
			return derr
		}
		return err
	}
	if sbx.IsDeleting() {
		_, derr := c.deps.Store.Delete(ctx, model.KindPortForward, pfd.ID)
		if errors.Is(derr, store.ErrNotFound) {
			return nil
		}
		return derr
	}

	now := c.deps.NowTime()
	status := pfd.Status
	statusChanged := false

	if pfd.TenantID != "" && sbx.TenantID != "" && pfd.TenantID != sbx.TenantID {
		if status.Phase != PhaseInvalid {
			status.Phase = PhaseInvalid
			statusChanged = true
		}
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Valid",
			Status:             model.ConditionFalse,
			Reason:             "TenantMismatch",
			ObservedGeneration: pfd.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		if statusChanged {
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindPortForward, pfd.ID, pfd.ResourceVersion, status, status.Phase)
			return err
		}
		return nil
	}

	desiredPhase := PhasePending
	boundAddr := ""
	if sbx.Status.Phase == "Running" && sbx.Status.Endpoints.OverlayIP != "" {
		candidateAddr := fmt.Sprintf("%s:%d", sbx.Status.Endpoints.OverlayIP, pfd.Spec.ListenPort)
		// Check for listen-port collisions across active PortForwards.
		allPFDs, _, pErr := store.ListTyped[model.PortForward](ctx, c.deps.Store, model.KindPortForward, store.ListFilter{})
		if pErr != nil {
			return pErr
		}
		portConflict := ""
		for _, other := range allPFDs {
			if other.ID == pfd.ID || other.IsDeleting() || other.Status.Phase == PhaseInvalid {
				continue
			}
			if other.Spec.ListenPort == pfd.Spec.ListenPort && (other.Status.BoundAddress == candidateAddr || other.Spec.NodeID == pfd.Spec.NodeID) {
				if other.CreatedAt.Before(pfd.CreatedAt) || (other.CreatedAt.Equal(pfd.CreatedAt) && other.ID < pfd.ID) {
					portConflict = other.ID
					break
				}
			}
		}
		if portConflict != "" {
			if status.Phase != PhaseInvalid {
				status.Phase = PhaseInvalid
				statusChanged = true
			}
			if model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Valid",
				Status:             model.ConditionFalse,
				Reason:             "PortConflict",
				Message:            fmt.Sprintf("listen port %d conflicts with port forward %s", pfd.Spec.ListenPort, portConflict),
				ObservedGeneration: pfd.Generation,
				LastTransitionTime: now,
			}) {
				statusChanged = true
			}
			if statusChanged {
				_, err := c.deps.Store.UpdateStatus(ctx, model.KindPortForward, pfd.ID, pfd.ResourceVersion, status, status.Phase)
				return err
			}
			return nil
		}
		desiredPhase = PhaseActive
		boundAddr = candidateAddr
	}
	if status.Phase != desiredPhase {
		status.Phase = desiredPhase
		statusChanged = true
	}
	if status.BoundAddress != boundAddr {
		status.BoundAddress = boundAddr
		statusChanged = true
	}
	if statusChanged {
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindPortForward, pfd.ID, pfd.ResourceVersion, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindPortForward)
		}
		return err
	}
	return nil
}

func isValidHostname(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	if strings.ContainsAny(h, " \t\r\n/\\:?#@") {
		return false
	}
	if strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return false
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-') {
				return false
			}
		}
	}
	return true
}
