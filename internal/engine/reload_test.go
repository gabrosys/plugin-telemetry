package engine_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/events"
	"github.com/gabrosys/plugin-telemetry/internal/planner"
	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/sources"
)

const alphaBeta = `alpha:
  query: SELECT 1 AS value
  metrics:
    - value:
        usage: GAUGE
        description: Alpha.
beta:
  query: SELECT 2 AS value
  metrics:
    - value:
        usage: GAUGE
        description: Beta.
`

const gamma = `gamma:
  query: SELECT 3 AS value
  metrics:
    - value:
        usage: GAUGE
        description: Gamma.
`

var _ = Describe("Planning", func() {
	plans := func(h *harness) func() int {
		return func() int { return h.logged(`"msg"="plan updated"`) }
	}

	It("plans nothing before the first facts", func() {
		release := make(chan struct{})
		h := run(func(url string) *memConfig { return newMemConfig(httpSettings(url), httpFiles()) },
			func(ctx context.Context, round int) (planner.Facts, error) {
				if round == 0 {
					select {
					case <-release:
					case <-ctx.Done():
						return planner.Facts{}, ctx.Err()
					}
				}
				return memPrimary, nil
			})
		h.advance(func() bool { return h.logged("configuration applied") == 1 && len(h.requests()) >= 2 })
		Expect(plans(h)()).To(BeZero())

		close(release)
		h.advance(func() bool { return plans(h)() == 1 })
		Expect(h.logged(`"msg"="plan updated" "jobs"=8`)).To(Equal(1))
	})

	It("replans when the sources or the settings change, and not when they stay", func() {
		h := run(func(url string) *memConfig { return newMemConfig(httpSettings(url), httpFiles()) }, primary)
		h.advance(func() bool { return plans(h)() == 1 })

		h.reload()
		h.cfg.set(func() { h.cfg.doc += "" })
		h.reload()
		Expect(plans(h)()).To(Equal(1))

		h.cfg.set(func() { h.cfg.files["/mem/queries.yaml"] = alphaBeta + gamma })
		h.reload()
		Expect(plans(h)()).To(Equal(2))
		h.advance(h.has("cnpg_otel_query_interval_seconds", map[string]string{"query": "gamma"}, 30))

		h.cfg.set(func() { h.cfg.doc = strings.Replace(h.cfg.doc, "defaultInterval: 30s", "defaultInterval: 45s", 1) })
		h.reload()
		Expect(plans(h)()).To(Equal(3))
		h.advance(h.has("cnpg_otel_query_interval_seconds", map[string]string{"query": "alpha"}, 45))
	})

	It("replans when the facts change and not when they repeat", func() {
		var standby atomic.Bool
		h := run(func(url string) *memConfig { return newMemConfig(fastSettings(url), httpFiles()) },
			func(context.Context, int) (planner.Facts, error) {
				f := memPrimary
				f.InRecovery = standby.Load()
				return f, nil
			})
		h.advance(func() bool { return len(h.roundTimes()) >= 3 })
		Expect(plans(h)()).To(Equal(1))

		standby.Store(true)
		h.advance(func() bool { return plans(h)() == 2 })
		n := len(h.roundTimes())
		h.advance(func() bool { return len(h.roundTimes()) >= n+2 })
		Expect(plans(h)()).To(Equal(2))
	})
})

var _ = Describe("Event planning", func() {
	It("event window state", func() {
		var (
			standby atomic.Bool
			windows atomic.Pointer[events.Windows]
		)
		ev := sources.EventQuery{Query: "SELECT now() AS ts WHERE $1::timestamptz < $2", TimestampColumn: "ts", Interval: 30 * time.Second, Tolerance: 5 * time.Second}
		file := func(q sources.EventQuery) string {
			return fmt.Sprintf("ev:\n  query: %q\n  timestampColumn: %s\n  interval: %s\n  tolerance: %s\n", q.Query, q.TimestampColumn, q.Interval, q.Tolerance)
		}
		h := runWith(func(url string) *memConfig {
			files := httpFiles()
			files["/mem/events.yaml"] = file(ev)
			return newMemConfig(fastSettings(url)+fmt.Sprintf("events:\n  endpoint: %s/v1/logs\n  sources: [/mem/events.yaml]\n", url), files)
		}, func(context.Context, int) (planner.Facts, error) {
			f := memPrimary
			f.InRecovery = standby.Load()
			return f, nil
		}, runOptions{windows: func(w *events.Windows) { windows.Store(w) }})
		plans := func() int { return h.logged(`"msg"="plan updated"`) }
		state := func(q sources.EventQuery) *events.State {
			return windows.Load().Get(events.Key{Query: "ev", Database: "postgres"}, events.Define("ev", q, queries.Options{}).Fingerprint)
		}
		lower := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
		succeed := func(q sources.EventQuery) {
			GinkgoHelper()
			s := state(q)
			Expect(s).NotTo(BeNil())
			Expect(s.First()).To(BeTrue())
			s.Lower, s.Upper = lower, lower.Add(q.Tolerance)
		}
		h.advance(func() bool { return plans() == 1 })
		succeed(ev)

		By("a rebuild with the definition unchanged")
		h.cfg.set(func() { h.cfg.files["/mem/queries.yaml"] = alphaBeta + gamma })
		h.reload()
		h.advance(func() bool { return plans() == 2 })
		Expect(h.logged("configuration applied")).To(Equal(2))
		Expect(state(ev).Lower).To(Equal(lower))
		Expect(state(ev).First()).To(BeFalse())

		n := 2
		for _, change := range []func(*sources.EventQuery){
			func(q *sources.EventQuery) { q.Query += " AND true" },
			func(q *sources.EventQuery) { q.Tolerance = 6 * time.Second },
			func(q *sources.EventQuery) { q.Interval = time.Minute },
		} {
			prev := ev
			change(&ev)
			h.cfg.set(func() { h.cfg.files["/mem/events.yaml"] = file(ev) })
			h.reload()
			n++
			h.advance(func() bool { return plans() == n })
			Expect(state(prev)).To(BeNil())
			succeed(ev)
		}

		By("a job dropped on a replica and added again on a primary")
		standby.Store(true)
		h.advance(func() bool { return plans() == n+1 })
		Expect(state(ev)).To(BeNil())
		standby.Store(false)
		h.advance(func() bool { return plans() == n+2 })
		Expect(state(ev).First()).To(BeTrue())
	})
})
