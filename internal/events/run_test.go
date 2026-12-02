package events_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/events"
	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/sources"
)

var _ = Describe("Finish", func() {
	It("queue full", func() {
		d := events.Define("ev", sources.EventQuery{
			Query: "SELECT now() AS ts", TimestampColumn: "ts", Interval: 10 * time.Second, Tolerance: 2 * time.Second,
		}, queries.Options{})
		key := events.Key{Query: "ev", Database: "app"}
		var w events.Windows
		w.Plan(map[events.Key]string{key: d.Fingerprint})
		stats, counter := newStats()
		q := &memQueue{max: 65536}

		upper := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		run := w.Begin(key, &d, upper, upper)
		Expect(run).NotTo(BeNil())
		run.Records = []events.Record{{Query: "ev", Database: "app", Size: 40000}, {Query: "ev", Database: "app", Size: 40000}}
		Expect(w.Finish(run, q, 50000, stats)).To(BeTrue())

		Expect(q.take()).To(BeEmpty())
		Expect(counter("cnpg_otel_event_records_dropped_total", dropped("app", events.DropQueueFull)...)).To(Equal(int64(2)))
		Expect(counter("cnpg_otel_event_records_total", queryDB("app")...)).To(BeZero())
		s, ok := w.Get(key, d.Fingerprint)
		Expect(ok).To(BeTrue())
		Expect(s.Lower).To(Equal(upper.Add(-2 * time.Second)))
	})
})
