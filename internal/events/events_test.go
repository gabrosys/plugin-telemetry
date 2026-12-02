package events_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
