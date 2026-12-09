// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package util

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	argoconfig "github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/hydrator"
	hydratorfake "github.com/argoproj/argo-workflows/v4/workflow/hydrator/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/packer"
	"k8s.io/client-go/kubernetes"
)

type lazyOffloadHydrator struct {
	mu sync.Mutex
	// loadConfig reads persistence settings and a revision token (ConfigMap
	// resourceVersion). Used by production NewLazyOffloadHydrator.
	loadConfig PersistConfigLoader
	kube       kubernetes.Interface
	// initFn is a test-only builder that returns (inner, revision). Empty
	// revision disables revision-based cache invalidation.
	initFn         func(context.Context) (hydrator.Interface, string, error)
	inner          hydrator.Interface
	configRevision string
	// cacheGeneration increments on every cache mutation so a build that
	// started against an older generation cannot overwrite a newer install.
	cacheGeneration uint64
	// activeOps counts in-flight Hydrate/Dehydrate calls per inner instance so
	// a ConfigMap reload can retire an instance without Close() racing an
	// operation that may still reopen Argo's SessionProxy pool.
	activeOps map[hydrator.Interface]int
	// pendingClose holds retired instances that still have activeOps > 0.
	pendingClose map[hydrator.Interface]struct{}
}

// PersistConfigLoader loads Argo persistence config, the namespace for persistence
// secrets, and a revision token (typically the workflow-controller ConfigMap
// resourceVersion) so enabled hydrators can pick up config changes.
type PersistConfigLoader func(ctx context.Context) (*argoconfig.PersistConfig, string, string, error)

// NewLazyOffloadHydrator returns a hydrator that lazily connects to Argo's offload database.
// Initialization is retried on each offload read/write until it succeeds. When the
// ConfigMap revision changes, a previously cached real hydrator is discarded.
func NewLazyOffloadHydrator(kube kubernetes.Interface, load PersistConfigLoader) hydrator.Interface {
	return &lazyOffloadHydrator{kube: kube, loadConfig: load}
}

func newLazyOffloadHydrator(initFn func(context.Context) (hydrator.Interface, string, error)) hydrator.Interface {
	return &lazyOffloadHydrator{initFn: initFn}
}

// TryInitLazyOffloadHydrator probes offload configuration once at startup.
// For the production ConfigMap loader it only reads Kubernetes configuration and
// never opens the offload database, so a hung PostgreSQL ping cannot block
// API-server startup past the caller's deadline. The lazy hydrator remains
// installed and connects on the first Hydrate/Dehydrate that needs offload.
// Test-only initFn builders still eagerly construct their inner hydrator.
func TryInitLazyOffloadHydrator(h hydrator.Interface, ctx context.Context) (bool, error) {
	lazy, ok := h.(*lazyOffloadHydrator)
	if !ok {
		return false, nil
	}
	if lazy.loadConfig != nil {
		persist, _, revision, err := lazy.loadConfig(ctx)
		if err != nil {
			return false, err
		}
		lazy.mu.Lock()
		defer lazy.mu.Unlock()
		if persist == nil || !persist.NodeStatusOffload {
			_ = lazy.replaceInnerLocked(hydratorfake.Noop, revision)
			return false, nil
		}
		// Cache the ConfigMap revision without creating a SessionProxy so the
		// first request-scoped ensure can rebuild under its own context.
		lazy.configRevision = revision
		lazy.cacheGeneration++
		return true, nil
	}
	inner, err := lazy.ensureInner(ctx)
	if err != nil {
		return false, err
	}
	return inner != hydratorfake.Noop, nil
}

func closeHydratorIfPossible(h hydrator.Interface) {
	if h == nil || h == hydratorfake.Noop {
		return
	}
	if closer, ok := h.(io.Closer); ok {
		_ = closer.Close()
	}
}

func (l *lazyOffloadHydrator) retireInnerLocked(prev hydrator.Interface) {
	if prev == nil || prev == hydratorfake.Noop {
		return
	}
	if l.activeOps != nil && l.activeOps[prev] > 0 {
		if l.pendingClose == nil {
			l.pendingClose = make(map[hydrator.Interface]struct{})
		}
		l.pendingClose[prev] = struct{}{}
		return
	}
	closeHydratorIfPossible(prev)
}

func (l *lazyOffloadHydrator) replaceInnerLocked(next hydrator.Interface, revision string) hydrator.Interface {
	if l.inner != nil && l.inner != next {
		l.retireInnerLocked(l.inner)
	}
	l.inner = nil
	l.configRevision = revision
	l.cacheGeneration++
	if next == hydratorfake.Noop {
		return next
	}
	l.inner = next
	return l.inner
}

func (l *lazyOffloadHydrator) releaseInner(inner hydrator.Interface) func() {
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.activeOps == nil {
			return
		}
		l.activeOps[inner]--
		if l.activeOps[inner] <= 0 {
			delete(l.activeOps, inner)
			if _, pending := l.pendingClose[inner]; pending {
				delete(l.pendingClose, inner)
				closeHydratorIfPossible(inner)
			}
		}
	}
}

func (l *lazyOffloadHydrator) acquireInner(ctx context.Context) (hydrator.Interface, func(), error) {
	// Config load and hydrator construction happen outside l.mu so release()
	// never waits on Kubernetes or database I/O held by another acquire.
	// Re-validate under the lock so a concurrent replacement cannot hand out
	// an already-retired (closed) instance.
	for {
		inner, err := l.ensureInner(ctx)
		if err != nil {
			return nil, nil, err
		}
		l.mu.Lock()
		if inner == hydratorfake.Noop || l.inner == inner {
			if l.activeOps == nil {
				l.activeOps = make(map[hydrator.Interface]int)
			}
			l.activeOps[inner]++
			l.mu.Unlock()
			return inner, l.releaseInner(inner), nil
		}
		l.mu.Unlock()
	}
}

func (l *lazyOffloadHydrator) ensureInner(ctx context.Context) (hydrator.Interface, error) {
	if l.loadConfig != nil {
		return l.ensureInnerFromConfig(ctx)
	}
	return l.ensureInnerFromInitFn(ctx)
}

func (l *lazyOffloadHydrator) ensureInnerFromConfig(ctx context.Context) (hydrator.Interface, error) {
	// Snapshot generation before the ConfigMap load so a concurrent install of
	// a newer revision cannot be overwritten by this older load/build.
	l.mu.Lock()
	gen := l.cacheGeneration
	cachedRevision := l.configRevision
	cached := l.inner
	l.mu.Unlock()

	persist, secretsNamespace, revision, err := l.loadConfig(ctx)
	if err != nil {
		// Recheck under the lock: another goroutine may have installed a
		// healthy hydrator while this ConfigMap GET was in flight.
		l.mu.Lock()
		cur := l.inner
		l.mu.Unlock()
		if cur != nil {
			return cur, nil
		}
		if cached != nil {
			// Keep serving the snapshotted hydrator if the ConfigMap is
			// temporarily unreadable; session-recovery paths still clear on
			// hard DB errors.
			return cached, nil
		}
		return nil, err
	}
	if cached != nil && revision != "" && revision == cachedRevision {
		return cached, nil
	}
	return l.installFromPersist(ctx, persist, secretsNamespace, revision, gen)
}

func (l *lazyOffloadHydrator) installFromPersist(
	ctx context.Context,
	persist *argoconfig.PersistConfig,
	secretsNamespace string,
	revision string,
	expectedGen uint64,
) (hydrator.Interface, error) {
	if persist == nil || !persist.NodeStatusOffload {
		l.mu.Lock()
		if l.cacheGeneration != expectedGen {
			cur := l.inner
			l.mu.Unlock()
			if cur != nil {
				return cur, nil
			}
			return l.ensureInnerFromConfig(ctx)
		}
		if l.inner != nil && revision != "" && revision == l.configRevision {
			cur := l.inner
			l.mu.Unlock()
			return cur, nil
		}
		out := l.replaceInnerLocked(hydratorfake.Noop, revision)
		l.mu.Unlock()
		return out, nil
	}

	// Build outside the lock so concurrent release() calls stay responsive.
	built, err := CreateWorkflowHydrator(ctx, l.kube, persist, secretsNamespace)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.cacheGeneration != expectedGen {
		// A newer install won while this load/build ran; discard the stale
		// result. Prefer the current cache when present so concurrent recovery
		// does not discard a healthy replacement and rebuild again.
		closeHydratorIfPossible(built)
		cur := l.inner
		l.mu.Unlock()
		if cur != nil {
			return cur, nil
		}
		return l.ensureInnerFromConfig(ctx)
	}
	if l.inner != nil && revision != "" && revision == l.configRevision {
		if built != l.inner {
			closeHydratorIfPossible(built)
		}
		cur := l.inner
		l.mu.Unlock()
		return cur, nil
	}
	out := l.replaceInnerLocked(built, revision)
	l.mu.Unlock()
	return out, nil
}

func (l *lazyOffloadHydrator) ensureInnerFromInitFn(ctx context.Context) (hydrator.Interface, error) {
	if l.initFn == nil {
		return nil, fmt.Errorf("argo offload hydrator is not initialized")
	}
	l.mu.Lock()
	// Unversioned initFns (empty revision) keep the previous "init once"
	// behavior for session-recovery tests.
	if l.inner != nil && l.configRevision == "" {
		inner := l.inner
		l.mu.Unlock()
		return inner, nil
	}
	gen := l.cacheGeneration
	l.mu.Unlock()

	inner, revision, err := l.initFn(ctx)
	if err != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.inner != nil {
			return l.inner, nil
		}
		return nil, err
	}
	l.mu.Lock()
	if l.cacheGeneration != gen {
		if inner != hydratorfake.Noop {
			closeHydratorIfPossible(inner)
		}
		cur := l.inner
		l.mu.Unlock()
		if cur != nil {
			return cur, nil
		}
		return l.ensureInnerFromInitFn(ctx)
	}
	if l.inner != nil && revision != "" && revision == l.configRevision {
		if inner != l.inner {
			closeHydratorIfPossible(inner)
		}
		cur := l.inner
		l.mu.Unlock()
		return cur, nil
	}
	// Offload may be toggled; do not cache the no-op hydrator so later reads
	// can pick up an enabled persistence config without restart. Still record
	// the revision so an enabled→disabled flip clears a real cached hydrator.
	out := l.replaceInnerLocked(inner, revision)
	l.mu.Unlock()
	return out, nil
}

// clearInnerIfSame drops the cached hydrator only when it is still the instance
// that failed. Concurrent recovery against the same closed session must not
// discard a healthy replacement another goroutine already installed.
func (l *lazyOffloadHydrator) clearInnerIfSame(failed hydrator.Interface) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inner == failed {
		l.retireInnerLocked(l.inner)
		l.inner = nil
		l.configRevision = ""
		l.cacheGeneration++
	}
}

// isUnusableOffloadSessionError reports errors that mean the cached Argo SessionProxy
// (or similar DB session) can no longer serve hydrate/dehydrate until re-initialized.
func isUnusableOffloadSessionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session proxy is closed") ||
		strings.Contains(msg, "sql: database is closed")
}

func (l *lazyOffloadHydrator) callWithSessionRecovery(
	ctx context.Context,
	op func(hydrator.Interface) error,
) error {
	inner, release, err := l.acquireInner(ctx)
	if err != nil {
		return fmt.Errorf("argo offload hydrator is not ready: %w", err)
	}
	err = op(inner)
	release()
	if err == nil || !isUnusableOffloadSessionError(err) {
		return err
	}
	// Argo's SessionProxy closes itself after exhausted reconnect attempts and
	// stays closed. Clear only the failed instance (compare-and-swap under the
	// lock) so a concurrent recovery cannot discard a healthy replacement, then
	// rebuild at most once on this call.
	failed := inner
	l.clearInnerIfSame(failed)
	inner, release, initErr := l.acquireInner(ctx)
	if initErr != nil {
		return fmt.Errorf("argo offload hydrator is not ready: %w", initErr)
	}
	defer release()
	return op(inner)
}

func (l *lazyOffloadHydrator) IsHydrated(wf *wfv1.Workflow) bool {
	return wf.Status.CompressedNodes == "" && !wf.Status.IsOffloadNodeStatus()
}

func (l *lazyOffloadHydrator) Hydrate(ctx context.Context, wf *wfv1.Workflow) error {
	ctx = withArgoLogger(ctx)
	if err := packer.DecompressWorkflow(ctx, wf); err != nil {
		return err
	}
	if !wf.Status.IsOffloadNodeStatus() {
		return nil
	}
	return l.callWithSessionRecovery(ctx, func(inner hydrator.Interface) error {
		return inner.Hydrate(ctx, wf)
	})
}

func (l *lazyOffloadHydrator) Dehydrate(ctx context.Context, wf *wfv1.Workflow) error {
	if !l.IsHydrated(wf) {
		return nil
	}
	ctx = withArgoLogger(ctx)
	compressErr := packer.CompressWorkflowIfNeeded(ctx, wf)
	if compressErr == nil {
		wf.Status.OffloadNodeStatusVersion = ""
		return nil
	}
	if !packer.IsTooLargeError(compressErr) {
		return compressErr
	}
	err := l.callWithSessionRecovery(ctx, func(inner hydrator.Interface) error {
		if inner == hydratorfake.Noop {
			return compressErr
		}
		return inner.Dehydrate(ctx, wf)
	})
	return err
}

func (l *lazyOffloadHydrator) HydrateWithNodes(wf *wfv1.Workflow, nodes wfv1.Nodes) {
	wf.Status.Nodes = nodes
	wf.Status.CompressedNodes = ""
	wf.Status.OffloadNodeStatusVersion = ""
}
