package cli

import (
	"context"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/gabrosys/pgotlp/engine"

	"github.com/gabrosys/plugin-telemetry/internal/kubesource"
)

// FormatSamples is formatSamples.
var FormatSamples = formatSamples

// FileOptions is fileOptions.
var FileOptions = fileOptions

// SnapshotTimeout is snapshotTimeout.
const SnapshotTimeout = snapshotTimeout

// SetMemlimit replaces the function that applies the memory limit and returns the function that restores it.
func SetMemlimit(f func(func(string) ([]byte, error), func(string) string) (int64, error)) (restore func()) {
	prev := setMemoryLimit
	setMemoryLimit = f
	return func() { setMemoryLimit = prev }
}

// KubeSource is kubeSource.
type KubeSource = kubeSource

// SetKubeSources replaces the constructors of the Kubernetes source and of its snapshot, and returns the function that restores them.
func SetKubeSources(
	run func(kubesource.Options) KubeSource,
	snap func(context.Context, kubesource.Options, time.Duration) (engine.Config, error),
) (restore func()) {
	prevRun, prevSnap := newKubeSource, snapshotKubeSource
	newKubeSource, snapshotKubeSource = run, snap
	return func() { newKubeSource, snapshotKubeSource = prevRun, prevSnap }
}

// SetOperatorManager replaces the constructor of the operator's manager and returns the function that restores it.
func SetOperatorManager(f func(namespace, configMap string) (manager.Manager, error)) (restore func()) {
	prev := newOperatorManager
	newOperatorManager = f
	return func() { newOperatorManager = prev }
}
