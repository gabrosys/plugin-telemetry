package events_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"

	"github.com/gabrosys/plugin-telemetry/internal/events"
	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/sources"
)

var _ = Describe("Define", func() {
	q := sources.EventQuery{Query: "SELECT now() AS ts", TimestampColumn: "ts", Interval: time.Minute, Tolerance: time.Second}

	It("event name", func() {
		Expect(events.Define("audit", q, queries.Options{}).EventName).To(Equal("audit"))
		named := q
		named.Name = "audit.row"
		Expect(events.Define("audit", named, queries.Options{}).EventName).To(Equal("audit.row"))
	})
})

var _ = Describe("Size", func() {
	It("counts each map entry and list element, nested included", func() {
		// {"a":1,"b":[1,{"c":2}]}: 23 bytes of JSON, 5 values.
		body := attribute.MapValue(
			attribute.Int("a", 1),
			attribute.KeyValue{Key: "b", Value: attribute.SliceValue(attribute.IntValue(1), attribute.MapValue(attribute.Int("c", 2)))},
		)
		Expect(events.Size(body)).To(Equal(23 + events.RecordCost + 5*events.ValueCost))
	})
})
