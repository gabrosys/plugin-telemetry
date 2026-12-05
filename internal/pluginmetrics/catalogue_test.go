package pluginmetrics_test

import (
	"bytes"
	"strings"

	"github.com/gabrosys/pgotlp/selfmetrics"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/pluginmetrics"
	"github.com/gabrosys/plugin-telemetry/test/fixture"
)

const (
	goldenDir  = "../../docs"
	goldenName = "self-metrics.md"
)

var _ = Describe("Catalogue", func() {
	type row struct {
		component              selfmetrics.Component
		name, instrument, unit string
		attributes             []string
	}

	It("lists the collection metrics and the plugin's own", func() {
		var got []row
		for _, m := range pluginmetrics.Catalogue() {
			got = append(got, row{m.Component, m.Name, string(m.Instrument), m.Unit, m.Attributes})
			Expect(m.Description).NotTo(BeEmpty(), m.Name)
		}
		engine, plugin := selfmetrics.ComponentEngine, pluginmetrics.ComponentPlugin
		Expect(got).To(Equal([]row{
			{engine, pluginmetrics.Collections, "counter", "", nil},
			{engine, pluginmetrics.CollectionErrors, "counter", "", []string{"collector"}},
			{engine, pluginmetrics.LastCollectionErr, "gauge", "", nil},
			{engine, pluginmetrics.CollectionDuration, "gauge", "", []string{"collector"}},
			{plugin, pluginmetrics.HookCalls, "counter", "{call}", []string{"service", "operation", "outcome"}},
			{plugin, pluginmetrics.HookDuration, "histogram", "s", []string{"service", "operation"}},
			{plugin, pluginmetrics.IdentityReconciles, "counter", "{reconcile}", []string{"outcome", "reason"}},
		}))
	})

	It("gives the collection metrics CloudNativePG's descriptions", func() {
		for name, want := range map[string]string{
			pluginmetrics.Collections:        "Total number of times PostgreSQL was accessed for metrics.",
			pluginmetrics.CollectionErrors:   "Total errors occurred accessing PostgreSQL for metrics.",
			pluginmetrics.LastCollectionErr:  "1 if the last collection ended with error, 0 otherwise.",
			pluginmetrics.CollectionDuration: "Collection time duration in seconds",
		} {
			m, ok := pluginmetrics.Lookup(name)
			Expect(ok).To(BeTrue(), name)
			Expect(m.Description).To(Equal(want), name)
		}
	})

	It("orders the sections engine, plugin, export, each metric once", func() {
		text := string(fixture.Read(GinkgoTB(), goldenDir, goldenName))
		engine, plugin, export := strings.Index(text, "## Engine"), strings.Index(text, "## Plugin"), strings.Index(text, "## Export")
		Expect(engine).To(BeNumerically("<", strings.Index(text, "| `pgotlp_query_runs_total` |")))
		Expect(strings.Index(text, "| `cnpg_collector_collections_total` |")).To(BeNumerically("<", plugin))
		Expect(plugin).To(BeNumerically("<", strings.Index(text, "| `"+pluginmetrics.HookCalls+"` |")))
		Expect(plugin).To(BeNumerically("<", export))
		Expect(export).To(BeNumerically("<", strings.Index(text, "| `pgotlp_exports_total` |")))
		Expect(strings.Count(text, "| `pgotlp_exports_total` |")).To(Equal(1))
	})

	It("renders the committed markdown", func() {
		var buf bytes.Buffer
		Expect(pluginmetrics.Render(&buf, pluginmetrics.All())).To(Succeed())
		Expect(buf.String()).To(Equal(string(fixture.Golden(GinkgoTB(), goldenDir, goldenName, buf.Bytes()))))
	})

	It("fails for a component without a section and writes nothing", func() {
		var out bytes.Buffer
		err := pluginmetrics.Render(&out, append(pluginmetrics.All(), selfmetrics.Metric{Name: "m", Component: "other"}))
		Expect(err).To(MatchError(And(ContainSubstring(`"m"`), ContainSubstring(`"other"`))))
		Expect(out.Len()).To(BeZero())
	})
})
