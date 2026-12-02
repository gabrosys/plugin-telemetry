package engine_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gabrosys/plugin-telemetry/internal/engine"
	"github.com/gabrosys/plugin-telemetry/internal/events"
	"github.com/gabrosys/plugin-telemetry/internal/executor"
	"github.com/gabrosys/plugin-telemetry/internal/planner"
	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/selfmetrics"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
	"github.com/gabrosys/plugin-telemetry/internal/sources"
	"github.com/gabrosys/plugin-telemetry/test/otlptest"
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

	It("failed run log", func(ctx SpecContext) {
		lctx, lines := withLines(ctx)
		pgErr := &pgconn.PgError{Severity: "ERROR", Code: "42P18", Message: "could not determine data type of parameter $1"}
		before, after, failed, _, err := engine.RecordEvent(lctx, job, upper, false, func(*events.Run) executor.Result {
			return executor.Result{Job: job, Outcome: selfmetrics.OutcomeError, Started: started, Err: fmt.Errorf("event query: %w", pgErr)}
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(Equal(int64(1)))
		Expect(after).To(Equal(before))
		Expect(lines()).To(ContainElement(SatisfyAll(
			ContainSubstring(`"msg"="query failed"`), ContainSubstring(`"query"="ev"`), ContainSubstring("SQLSTATE 42P18"),
		)))
	})
})

// logRequests returns the logs requests among reqs.
func logRequests(reqs []otlptest.Request) []otlptest.Request {
	var out []otlptest.Request
	for _, r := range reqs {
		if r.Logs != nil {
			out = append(out, r)
		}
	}
	return out
}

// logsResource returns the resource attributes of the first resource of the logs request req.
func logsResource(req otlptest.Request) map[string]string {
	GinkgoHelper()
	rls := req.Logs.GetResourceLogs()
	Expect(rls).NotTo(BeEmpty())
	return attrMap(rls[0].GetResource().GetAttributes())
}

var _ = Describe("Event export reload", func() {
	It("rebuild", func() {
		config := func(url, team string, interval time.Duration) string {
			doc := strings.Replace(eventsSettings(url), "exportInterval: 1s", "exportInterval: "+interval.String(), 1)
			return doc + "resourceAttributes:\n  team: " + team + "\n"
		}
		var current atomic.Pointer[func() (any, func([]events.Record) bool)]
		h := runWith(func(url string) *memConfig {
			files := httpFiles()
			files["/mem/events.yaml"] = eventQueries("ev")
			return newMemConfig(config(url, "a", 10*time.Minute), files)
		}, primary, runOptions{queue: func(f func() (any, func([]events.Record) bool)) { current.Store(&f) }})
		record := func(body string) []events.Record {
			var r otellog.Record
			r.SetBody(attribute.StringValue(body))
			return []events.Record{{Record: r, Query: "ev", Database: "app", Size: len(body)}}
		}
		// Steps the clock only while the loop waits, so each tick timer it arms is its exact wait.
		tick := func(timers, requests int) []otlptest.Request {
			GinkgoHelper()
			Eventually(h.eventLoopTimers).Should(HaveLen(timers))
			h.clk.Step(h.eventLoopTimers()[timers-1])
			Eventually(func() []otlptest.Request { return logRequests(h.requests()) }).Should(HaveLen(requests))
			return logRequests(h.requests())
		}

		Eventually(func() bool { return current.Load() != nil }).Should(BeTrue())
		var first any
		Eventually(func() bool {
			sink, enqueue := (*current.Load())()
			first = sink
			return sink != nil && enqueue(record("a"))
		}).Should(BeTrue())
		reqs := tick(1, 1)
		Expect(logsResource(reqs[0])).To(HaveKeyWithValue("team", "a"))
		Eventually(h.eventLoopTimers).Should(HaveLen(2))
		Expect(h.eventLoopTimers()[1]).To(Equal(10 * time.Minute))

		h.cfg.set(func() { h.cfg.doc = config(h.srv.URL, "b", 3*time.Second) })
		h.change()
		Eventually(func() bool {
			sink, enqueue := (*current.Load())()
			return sink != nil && sink != first && enqueue(record("b"))
		}).Should(BeTrue())
		reqs = tick(3, 2)
		Expect(logsResource(reqs[1])).To(HaveKeyWithValue("team", "b"))
		Eventually(h.eventLoopTimers).Should(HaveLen(4))
		Expect(h.eventLoopTimers()[3]).To(Equal(3 * time.Second))
	})
})
