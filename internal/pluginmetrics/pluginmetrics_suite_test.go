package pluginmetrics_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPluginMetrics(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Plugin Metrics Suite")
}
