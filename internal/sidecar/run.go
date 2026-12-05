package sidecar

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/cloudnative-pg/machinery/pkg/log"
	"github.com/gabrosys/pgotlp/engine"
	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/gabrosys/plugin-telemetry/internal/builtin"
)

// ReservedPrefix starts the plugin's own metric names; the engine disables a query whose metrics start with it.
const ReservedPrefix = "cnpg_otel_"

// Options configure Run.
type Options struct {
	Config engine.Config
	// Cluster and Namespace name the resource; Cluster also labels the built-ins.
	Cluster, Namespace string
	// Attributes returns the resource attributes of the newest settings Config built; nil means none.
	Attributes func() map[string]string
	// Object returns the Cluster the built-ins describe; nil means none.
	Object func() (*builtin.Cluster, bool)
	// Getenv reads the downward-API variables; nil means os.Getenv.
	Getenv func(string) string
}

// Run runs the engine with the built-in queries and metrics until ctx ends.
func Run(ctx context.Context, o Options) error {
	logger := log.FromContext(ctx)
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	object := o.Object
	if object == nil {
		object = func() (*builtin.Cluster, bool) { return nil, false }
	}
	instance, err := Instance(getenv, os.Hostname)
	if err != nil {
		logger.Info("naming the instance unknown", "error", err.Error())
	}
	err = engine.Run(ctx, engine.Options{
		Config:           o.Config,
		Logger:           slog.New(logr.ToSlogHandler(logger.GetLogger())),
		Resource:         resourceFunc(o.Cluster, o.Namespace, o.Attributes, getenv, instance),
		Extra:            builtin.Extra(object, getenv("POD_NAME"), o.Cluster),
		Queries:          builtin.Queries(),
		ReservedPrefixes: []string{ReservedPrefix},
	})
	if err != nil {
		return fmt.Errorf("run the engine: %w", err)
	}
	return nil
}

// resourceFunc returns the resource with the attributes attributes returns at each call; the engine calls
// it at every reload, so a change of the attributes reaches the exporters without a restart.
func resourceFunc(cluster, namespace string, attributes func() map[string]string, getenv func(string) string, instance string) func() *resource.Resource {
	return func() *resource.Resource {
		var attrs map[string]string
		if attributes != nil {
			attrs = attributes()
		}
		return Resource(cluster, namespace, attrs, getenv, instance)
	}
}
