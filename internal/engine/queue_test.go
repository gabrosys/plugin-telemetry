package engine_test

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"

	"github.com/gabrosys/plugin-telemetry/internal/engine"
	"github.com/gabrosys/plugin-telemetry/internal/events"
)

// column is a result column: its name, type and the text value of row i.
type column struct {
	name  string
	oid   uint32
	value func(i int) string
}

func intColumn(name string) column {
	return column{name, pgtype.Int8OID, func(i int) string { return fmt.Sprint(i) }}
}

func tsColumn(name string) column {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return column{name, pgtype.TimestamptzOID, func(i int) string {
		return start.Add(time.Duration(i) * time.Microsecond).Format("2006-01-02 15:04:05.999999Z07")
	}}
}

func textColumn(name string, size int) column {
	return column{name, pgtype.TextOID, func(i int) string {
		s := fmt.Sprint(i)
		return s + strings.Repeat("x", max(0, size-len(s)))
	}}
}

// eventRecords converts rows first to first+n-1 of cols as a run does, each record sized by events.Size.
func eventRecords(m *pgtype.Map, cols []column, first, n int) []events.Record {
	GinkgoHelper()
	recs := make([]events.Record, n)
	for r := range recs {
		kvs := make([]attribute.KeyValue, len(cols))
		for c, col := range cols {
			v, err := events.Convert(m, col.oid, pgtype.TextFormatCode, []byte(col.value(first+r)))
			Expect(err).NotTo(HaveOccurred())
			kvs[c] = attribute.KeyValue{Key: attribute.Key(col.name), Value: v}
		}
		body := attribute.MapValue(kvs...)
		size, err := events.Size(body)
		Expect(err).NotTo(HaveOccurred())
		var rec log.Record
		rec.SetEventName("ev")
		rec.SetTimestamp(time.Unix(int64(first+r), 0))
		rec.SetObservedTimestamp(time.Unix(int64(first+r), 0))
		rec.SetBody(body)
		rec.AddAttributes(attribute.String("db.namespace", "app"))
		recs[r] = events.Record{Record: rec, Query: "q", Database: "app", Size: size}
	}
	return recs
}

// heapAlloc is the heap in use; the second GC empties the sync.Pool victim caches.
func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	return s.HeapAlloc
}

var _ = Describe("The event queue's memory", Serial, func() {
	const maxQueued = 4 << 20

	thirty := make([]column, 30)
	for i := range thirty {
		if i%2 == 0 {
			thirty[i] = intColumn(fmt.Sprintf("n%02d", i))
		} else {
			thirty[i] = textColumn(fmt.Sprintf("t%02d", i), 8)
		}
	}
	nested := column{"doc", pgtype.JSONBOID, func(i int) string {
		return fmt.Sprintf(`{"user":{"id":%d,"name":"u%d","roles":["a","b","c"]},"tags":[%d,"x",{"k":"v%d"}],"ok":true}`, i, i, i, i)
	}}

	DescribeTable("holds no more heap than its accounted bytes", func(ctx SpecContext, cols []column, rowsPerRun int) {
		m := pgtype.NewMap()
		rq, q := engine.NewRunQueue(ctx, maxQueued)
		before := heapAlloc()
		accounted, n := 0, 0
		for {
			recs := eventRecords(m, cols, n, rowsPerRun)
			if !rq.Enqueue(recs) {
				break
			}
			for _, r := range recs {
				accounted += r.Size
			}
			n += len(recs)
		}
		growth := int(heapAlloc() - before)
		runtime.KeepAlive(q)
		GinkgoWriter.Printf("%d records, %d accounted bytes, %d heap bytes\n", n, accounted, growth)
		Expect(n).To(BeNumerically(">", 0))
		Expect(accounted).To(BeNumerically("<=", maxQueued))
		Expect(growth).To(BeNumerically("<=", accounted))
	},
		Entry("2 small columns", []column{intColumn("id"), tsColumn("ts")}, 100),
		Entry("30 small columns", thirty, 100),
		// 20400 bytes fill most of the 20480 bytes the allocator gives them.
		Entry("1 large text column", []column{tsColumn("ts"), textColumn("body", 20400)}, 10),
		Entry("nested jsonb", []column{tsColumn("ts"), nested}, 100),
	)
})
