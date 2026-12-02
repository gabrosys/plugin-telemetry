//go:build e2e

package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/gabrosys/plugin-telemetry/internal/scheduler"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
	"github.com/gabrosys/plugin-telemetry/test/e2e/otlp"
	"github.com/gabrosys/plugin-telemetry/test/pgtest"
)

// The event query of testdata/events.yaml and the table it reads.
const (
	eventDatabase  = "app"
	eventName      = "e2e.row"
	eventInterval  = 5 * time.Second
	eventTolerance = 2 * time.Second

	eventWriter         = "e2e_writer"
	eventWriterPassword = "writer-password"

	eventRows    = 100
	eventSpread  = 30 * time.Second
	restartRows  = 10
	engineDown   = 5 * time.Second
	restartLead  = 500 * time.Millisecond
	insertOneRow = "INSERT INTO e2e_events (payload) VALUES ($1) RETURNING id, ts, payload"
	insertBurst  = "INSERT INTO e2e_events (payload) SELECT 'restart-' || g FROM generate_series(1, $1::int) AS g " +
		"RETURNING id, ts, payload"
)

// eventTableSQL creates the table the event query reads, readable by the monitoring role, and its writer.
var eventTableSQL = []string{
	"CREATE TABLE e2e_events (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, " +
		"ts timestamptz NOT NULL DEFAULT now(), payload text NOT NULL)",
	"CREATE INDEX ON e2e_events (ts)",
	"GRANT SELECT ON e2e_events TO " + pgtest.MonitorUser,
	"CREATE ROLE " + eventWriter + " LOGIN PASSWORD '" + eventWriterPassword + "'",
	"GRANT SELECT, INSERT ON e2e_events TO " + eventWriter,
}

// eventRow is a row of e2e_events as the writer read it back.
type eventRow struct {
	id      int64
	ts      time.Time
	payload string
}

// eventRecord is one log record the collector wrote.
type eventRecord struct {
	Name     string
	Time     time.Time
	Observed time.Time
	Attrs    map[string]string
	Body     map[string]any
}

var logsUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// decodeEvents decodes every complete line of the collector's logs file.
func decodeEvents(data []byte) ([]eventRecord, error) {
	var out []eventRecord
	lines := bytes.Split(data, []byte("\n"))
	// The last element follows the last newline: empty, or a line still being written.
	for i, raw := range lines[:len(lines)-1] {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		req := &collogspb.ExportLogsServiceRequest{}
		if err := logsUnmarshal.Unmarshal(raw, req); err != nil {
			return nil, fmt.Errorf("decode logs line %d: %w", i+1, err)
		}
		for _, rl := range req.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				for _, lr := range sl.GetLogRecords() {
					out = append(out, eventRecord{
						Name:     lr.GetEventName(),
						Time:     time.Unix(0, int64(lr.GetTimeUnixNano())),         //nolint:gosec // OTLP nanoseconds fit int64
						Observed: time.Unix(0, int64(lr.GetObservedTimeUnixNano())), //nolint:gosec // as above
						Attrs:    otlp.Attributes(lr.GetAttributes()),
						Body:     bodyValues(lr.GetBody()),
					})
				}
			}
		}
	}
	return out, nil
}

// bodyValues returns a map body as Go values: strings, int64, float64 and bool; anything else as its text.
func bodyValues(v *commonpb.AnyValue) map[string]any {
	out := map[string]any{}
	for _, kv := range v.GetKvlistValue().GetValues() {
		switch x := kv.GetValue().GetValue().(type) {
		case *commonpb.AnyValue_StringValue:
			out[kv.GetKey()] = x.StringValue
		case *commonpb.AnyValue_IntValue:
			out[kv.GetKey()] = x.IntValue
		case *commonpb.AnyValue_DoubleValue:
			out[kv.GetKey()] = x.DoubleValue
		case *commonpb.AnyValue_BoolValue:
			out[kv.GetKey()] = x.BoolValue
		default:
			out[kv.GetKey()] = kv.GetValue().String()
		}
	}
	return out
}

// events returns every record the collector has written so far.
func events(ctx context.Context, g Gomega) []eventRecord {
	data, err := otelcol.copyFile(ctx, collectorLogs)
	g.Expect(err).NotTo(HaveOccurred())
	recs, err := decodeEvents(data)
	g.Expect(err).NotTo(HaveOccurred())
	return recs
}

// byID groups records by the id in their body; a record without an integer id fails g.
func byID(g Gomega, recs []eventRecord) map[int64][]eventRecord {
	out := map[int64][]eventRecord{}
	for _, r := range recs {
		id, ok := r.Body["id"].(int64)
		g.Expect(ok).To(BeTrue(), "record without an integer id: %v", r.Body)
		out[id] = append(out[id], r)
	}
	return out
}

// expectRecord checks a record against the row it was read from.
func expectRecord(g Gomega, r eventRecord, row eventRow) {
	g.Expect(r.Name).To(Equal(eventName), "id %d", row.id)
	g.Expect(r.Time).To(BeTemporally("==", row.ts), "id %d", row.id)
	g.Expect(r.Attrs).To(Equal(map[string]string{"db.namespace": eventDatabase}), "id %d", row.id)
	g.Expect(r.Body).To(Equal(map[string]any{
		"id": row.id, "ts": row.ts.UTC().Format(time.RFC3339Nano), "payload": row.payload,
	}), "id %d", row.id)
}

// writerConn connects to the event database as the table's writer.
func writerConn(ctx context.Context) *pgx.Conn {
	GinkgoHelper()
	cc, err := pgx.ParseConfig("sslmode=disable")
	Expect(err).NotTo(HaveOccurred())
	cc.Host, cc.Port, cc.User, cc.Password, cc.Database = pgServer.Host, pgServer.Port, eventWriter, eventWriterPassword, eventDatabase
	conn, err := pgx.ConnectConfig(ctx, cc)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(conn.Close)
	return conn
}

// insert runs a statement that returns id, ts and payload, and adds its rows to want.
func insert(ctx context.Context, conn *pgx.Conn, want map[int64]eventRow, sql string, args ...any) []eventRow {
	GinkgoHelper()
	rows, err := conn.Query(ctx, sql, args...)
	Expect(err).NotTo(HaveOccurred())
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (eventRow, error) {
		var row eventRow
		return row, r.Scan(&row.id, &row.ts, &row.payload)
	})
	Expect(err).NotTo(HaveOccurred())
	for _, row := range out {
		want[row.id] = row
	}
	return out
}

// sleepUntil returns at t, or fails when ctx ends first.
func sleepUntil(ctx context.Context, t time.Time) {
	GinkgoHelper()
	select {
	case <-ctx.Done():
		Fail("context ended before " + t.String())
	case <-time.After(time.Until(t)):
	}
}

// stopEngine stops the engine with SIGTERM and checks it exited cleanly.
func stopEngine(ctx context.Context) {
	GinkgoHelper()
	proc.cancel()
	Eventually(proc.exited).WithContext(ctx).WithTimeout(engineStopTimeout + 5*time.Second).Should(BeClosed())
	Expect(proc.err).To(MatchError(context.Canceled), "the engine did not exit cleanly on SIGTERM")
}

// itExportsEvents adds the event query spec; it restarts the engine, so a later spec sees a fresh process.
func itExportsEvents() {
	It("sends each row of an event query once, and the rows written while the engine restarts", func(ctx SpecContext) {
		eventExport := settings.DefaultEvents().ExportInterval
		// A row reaches the collector within a run, an export tick and a file flush.
		delivery := eventInterval + eventExport + flushInterval + slack
		conn := writerConn(ctx)
		want := map[int64]eventRow{}

		tick := time.NewTicker(eventSpread / eventRows)
		defer tick.Stop()
		for i := range eventRows {
			insert(ctx, conn, want, insertOneRow, "row-"+strconv.Itoa(i+1))
			select {
			case <-ctx.Done():
				Fail("context ended while inserting")
			case <-tick.C:
			}
		}
		Expect(want).To(HaveLen(eventRows))
		lastWrite := slices.MaxFunc(slices.Collect(maps.Values(want)), func(a, b eventRow) int { return a.ts.Compare(b.ts) }).ts

		Eventually(func(g Gomega) {
			got := byID(g, events(ctx, g))
			for id, row := range want {
				g.Expect(got).To(HaveKey(id), "id %d has not arrived", id)
				for _, r := range got[id] {
					expectRecord(g, r, row)
				}
			}
		}).WithContext(ctx).WithTimeout(delivery).WithPolling(time.Second).Should(Succeed())

		// The new first window opens at the stop + engineDown - interval - tolerance at the earliest, after these rows, so none is sent again.
		sleepUntil(ctx, lastWrite.Add(eventTolerance+time.Second))
		stopEngine(ctx)
		stopped := time.Now()

		// Restart gap = restartLead + startup + initial delay (< interval): within interval + tolerance while startup < tolerance - restartLead, so none may be lost.
		sleepUntil(ctx, stopped.Add(engineDown-restartLead))
		meanwhile := insert(ctx, conn, want, insertBurst, restartRows)
		Expect(meanwhile).To(HaveLen(restartRows))
		sleepUntil(ctx, stopped.Add(engineDown))
		var err error
		proc, err = startEngine(ctx, engineBin, filepath.Join(configDir, "engine.yaml"))
		Expect(err).NotTo(HaveOccurred())
		AddReportEntry("engine stopped for", proc.started.Sub(stopped))

		var gap time.Duration
		Eventually(func(g Gomega) {
			got := byID(g, events(ctx, g))
			gap = 0
			for _, row := range meanwhile {
				g.Expect(got).To(HaveKey(row.id), "id %d, written while the engine was stopped, has not arrived", row.id)
				for _, r := range got[row.id] {
					expectRecord(g, r, row)
				}
				// The first record of a row comes from the run that read it first.
				gap = max(gap, got[row.id][0].Observed.Sub(row.ts))
			}
		}).WithContext(ctx).WithTimeout(delivery + slack).WithPolling(time.Second).Should(Succeed())
		AddReportEntry("restart gap: first run start after the rows written while stopped", gap)
		Expect(gap).To(BeNumerically("<=", eventInterval+eventTolerance), "the restart gap is longer than interval + tolerance")

		// Each id exactly once: the duplicates of an overlap would have arrived by now.
		sleepUntil(ctx, time.Now().Add(delivery))
		recs := events(ctx, Default)
		got := byID(Default, recs)
		Expect(slices.Sorted(maps.Keys(got))).To(Equal(slices.Sorted(maps.Keys(want))))
		for id, rs := range got {
			Expect(rs).To(HaveLen(1), "id %d arrived %d times", id, len(rs))
		}

		// The next spec reads the new process's exports; every job of its first plan has run by then.
		sleepUntil(ctx, proc.started.Add(scheduler.MaxInitialDelay+slack))
	}, SpecTimeout(4*time.Minute))
}
