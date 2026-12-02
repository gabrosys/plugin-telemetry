package engine_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr/funcr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/engine"
	"github.com/gabrosys/plugin-telemetry/internal/events"
	"github.com/gabrosys/plugin-telemetry/internal/executor"
	"github.com/gabrosys/plugin-telemetry/internal/planner"
	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/selfmetrics"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
	"github.com/gabrosys/plugin-telemetry/internal/sources"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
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

var _ = Describe("Event runs", func() {
	It("skipped event run", func(ctx SpecContext) {
		d := events.Define("ev", sources.EventQuery{
			Query: "SELECT $1::timestamptz AS ts WHERE $2::timestamptz IS NOT NULL", TimestampColumn: "ts",
			Interval: time.Second, Tolerance: 2 * time.Second,
		}, queries.Options{})
		// The run waits its interval for a slot.
		job := planner.Job{Query: "ev", Database: "app", Interval: 100 * time.Millisecond, Fingerprint: d.Fingerprint, Def: &d.Definition, Event: &d}
		upper := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

		before, after, skipped, err := engine.SkippedEventRun(ctx, job, upper)
		Expect(err).NotTo(HaveOccurred())
		Expect(before.Lower).To(Equal(upper.Add(-2 * time.Second)))
		Expect(after).To(Equal(before))
		Expect(skipped).To(Equal(int64(1)))
	})
})

// withLines returns ctx with a logger that keeps its lines, and the lines so far.
func withLines(ctx context.Context) (context.Context, func() []string) {
	var (
		mu    sync.Mutex // guards lines
		lines []string
	)
	logger := funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, args)
	}, funcr.Options{})
	return ctrllog.IntoContext(ctx, logger), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

var _ = Describe("Event run results", func() {
	d := events.Define("ev", sources.EventQuery{
		Query: "SELECT $1::timestamptz AS ts WHERE $2::timestamptz IS NOT NULL", TimestampColumn: "ts",
		Interval: time.Second, Tolerance: 2 * time.Second,
	}, queries.Options{})
	job := planner.Job{Query: "ev", Database: "app", Interval: time.Second, Fingerprint: d.Fingerprint, Def: &d.Definition, Event: &d}
	upper := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	started := upper.Add(time.Second)

	It("false predicate", func(ctx SpecContext) {
		lctx, lines := withLines(ctx)
		before, after, ok, last, err := engine.RecordEvent(lctx, job, upper, false, func(*events.Run) executor.Result {
			return executor.Result{Job: job, Outcome: selfmetrics.OutcomeOK, Started: started}
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(Equal(int64(1)))
		Expect(last).To(Equal(float64(started.UnixNano()) / float64(time.Second)))
		Expect(after).To(Equal(before))
		Expect(lines()).NotTo(ContainElement(ContainSubstring("panic")))
	})

	It("window changed in flight", func(ctx SpecContext) {
		_, after, ok, last, err := engine.RecordEvent(ctx, job, upper, true, func(run *events.Run) executor.Result {
			return executor.Result{Job: job, Outcome: selfmetrics.OutcomeOK, Started: started, Event: run}
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeZero())
		Expect(last).To(BeZero())
		Expect(after).To(Equal(events.State{}))
	})
})
