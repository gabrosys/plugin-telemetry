package sidecar

import (
	"go.opentelemetry.io/otel/sdk/resource"
)

// ResourceFunc returns the engine's resource function for these values.
func ResourceFunc(cluster, namespace string, attributes func() map[string]string, getenv func(string) string, instance string) func() *resource.Resource {
	return resourceFunc(cluster, namespace, attributes, getenv, instance)
}
