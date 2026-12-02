package engine_test

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/engine"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
)

// kubeNames is a memConfig whose event sources carry the Kubernetes source's names, eventqueryset/<name>.
type kubeNames struct{ *memConfig }

func (k kubeNames) Settings() (settings.Settings, []byte, error) {
	s, data, err := k.memConfig.Settings()
	if s.Events != nil {
		for i, f := range s.Events.Sources {
			s.Events.Sources[i] = strings.TrimPrefix(f, "/mem/")
		}
	}
	return s, data, err
}

// eventSet is an EventQuerySet's spec.queries holding key, as the Kubernetes source serves it.
func eventSet(key, sql string) string {
	return fmt.Sprintf(`{%q:{"query":%q,"timestampColumn":"ts","interval":"30s","tolerance":"5s"}}`, key, sql)
}

var _ = Describe("Event query sources", func() {
	It("duplicate event key", func() {
		h := runWith(func(url string) *memConfig {
			files := httpFiles()
			files["eventqueryset/zz"] = eventSet("alpha", "SELECT 'zz'")
			files["eventqueryset/aa"] = eventSet("alpha", "SELECT 'aa'")
			return newMemConfig(httpSettings(url)+fmt.Sprintf(`events:
  endpoint: %s/v1/logs
  sources: [eventqueryset/zz, eventqueryset/aa]
`, url), files)
		}, primary, runOptions{config: func(c *memConfig) engine.Config { return kubeNames{c} }})

		h.advance(h.has("cnpg_otel_config_duplicate_queries_total", map[string]string{"source": "eventqueryset/aa"}, 1))
		Expect(h.has("cnpg_otel_config_duplicate_queries_total", map[string]string{"source": "eventqueryset/zz"}, 0)()).To(BeTrue())
		Expect(h.has("cnpg_otel_config_duplicate_queries_total", map[string]string{"source": "/mem/queries.yaml"}, 0)()).To(BeTrue())
		Expect(h.logged(`"msg"="query source overrides earlier queries"`)).To(Equal(1))
		Expect(h.loggedAll(`"msg"="query source overrides earlier queries"`, `"source"="eventqueryset/aa"`, `"queries"=["alpha"]`)).To(Equal(1))
	})
})
