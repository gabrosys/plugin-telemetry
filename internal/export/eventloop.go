package export

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/cloudnative-pg/machinery/pkg/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"k8s.io/utils/clock"

	"github.com/gabrosys/plugin-telemetry/internal/safe"
	"github.com/gabrosys/plugin-telemetry/internal/selfmetrics"
)

// dropExport is the drop reason of records an export dropped.
const dropExport = "export"

// EventLoop sends the event queue through one exporter on its own tick, one export at a time.
// A new exporter, export interval or request size takes a new EventLoop on the same queue.
type EventLoop struct {
	queue      *EventQueue
	exp        *LogExporter
	clk        clock.Clock
	rnd        *rand.Rand // used by Run only
	stats      *selfmetrics.Stats
	interval   time.Duration
	maxRecords int

	lastFailure string // the error.type of the last failed request, "" while requests succeed; Run only
}

// NewEventLoop returns an EventLoop that sends q through exp once per interval, at most maxRecords records per request.
func NewEventLoop(
	q *EventQueue, exp *LogExporter, clk clock.Clock, rnd *rand.Rand, stats *selfmetrics.Stats, interval time.Duration, maxRecords int,
) *EventLoop {
	return &EventLoop{queue: q, exp: exp, clk: clk, rnd: rnd, stats: stats, interval: interval, maxRecords: max(maxRecords, 1)}
}

// Run exports after a random offset below one interval and then once per interval, until ctx ends.
// It then makes one last export within the per-attempt timeout and shuts the exporter down.
func (l *EventLoop) Run(ctx context.Context) error {
	logger := log.FromContext(ctx).GetLogger()
	l.stats.RetainEventEndpoint(l.exp.ComponentType(), l.exp.address, l.exp.port)

	next := l.clk.Now().Add(time.Duration(l.rnd.Int64N(int64(l.interval))))
	for sleepUntil(ctx, l.clk, next) {
		at := next
		safe.Call(logger, "event export tick", func() {
			tctx, cancel := context.WithTimeout(ctx, at.Add(l.interval*9/10).Sub(l.clk.Now()))
			defer cancel()
			l.drain(tctx)
		})
		// Ticks that passed during the export are skipped: the next one sends what they would have.
		next = at.Add(l.interval)
		if now := l.clk.Now(); !next.After(now) {
			next = next.Add((now.Sub(next)/l.interval + 1) * l.interval)
		}
	}

	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.exp.s.Timeout)
	defer cancel()
	safe.Call(logger, "last event export", func() { l.drain(fctx) })
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer scancel()
	if err := l.exp.Shutdown(sctx); err != nil {
		log.FromContext(ctx).Error(err, "shut down events exporter", "otel.component.type", l.exp.ComponentType())
	}
	return nil
}

// drain sends the queued records in requests until the queue is empty or a request fails transiently.
func (l *EventLoop) drain(ctx context.Context) {
	l.queue.sending.Lock()
	defer l.queue.sending.Unlock()
	// The records queued now; later ones wait for the next drain.
	left := len(l.queue.head())
	for left > 0 {
		recs := l.queue.head()[:left]
		done, stop := l.send(ctx, recs[:l.request(recs)])
		l.queue.remove(done)
		left -= done
		if stop {
			return
		}
	}
}

// request returns how many of the first records go in one request: at most maxRecords, and at least
// one, within the request cap by record size.
func (l *EventLoop) request(recs []EventRecord) int {
	n, size := 0, 0
	for n < len(recs) && n < l.maxRecords && (n == 0 || size+recs[n].Size <= l.exp.maxRequest()) {
		size += recs[n].Size
		n++
	}
	return n
}

// send exports recs and returns how many leave the queue: all of them once accepted, rejected or
// refused for good, none on a transient failure, which stops the export. A request the SDK refuses
// as too large is sent in two halves.
func (l *EventLoop) send(ctx context.Context, recs []EventRecord) (done int, stop bool) {
	logger := log.FromContext(ctx)
	batch := make([]sdklog.Record, len(recs))
	for i := range recs {
		batch[i] = recs[i].Record
	}
	err := l.exp.export(ctx, batch)
	rec := selfmetrics.ExportRecord{
		Outcome: selfmetrics.OutcomeOK, At: l.clk.Now(), Points: len(recs),
		ComponentType: l.exp.ComponentType(), ServerAddress: l.exp.address, ServerPort: l.exp.port,
	}
	errorType, rejected := Classify(err)
	switch {
	case err == nil:
		l.recovered(logger)
	case errorType == errorTypeRejected:
		rec.Rejected = min(rejected, len(recs))
		l.failed(errorType, func() { logger.Info("event export partially rejected", "rejected", rejected, "error", err.Error()) })
	case errorType == errorTypeTooLarge && len(recs) > 1:
		half := (len(recs) + 1) / 2
		if done, stop = l.send(ctx, recs[:half]); stop {
			return done, true
		}
		rest, stop := l.send(ctx, recs[half:])
		return done + rest, stop
	default:
		rec.Outcome, rec.ErrorType = selfmetrics.OutcomeError, errorType
		gone := errorType == errorTypeTooLarge || permanent(err)
		l.failed(errorType, func() { logger.Error(err, "export events", "error.type", errorType, "dropped", gone) })
		l.stats.EventExport(rec)
		if !gone {
			return 0, true
		}
		dropped := map[selfmetrics.QueryDatabase]int{}
		for _, r := range recs {
			dropped[selfmetrics.QueryDatabase{Query: r.Query, Database: r.Database}]++
		}
		for k, n := range dropped {
			l.stats.EventDropped(k.Query, k.Database, dropExport, n)
		}
		return len(recs), false
	}
	l.stats.EventExport(rec)
	return len(recs), false
}

// failed logs with logFn unless the last failed request had the same error type.
func (l *EventLoop) failed(errorType string, logFn func()) {
	if errorType == l.lastFailure {
		return
	}
	l.lastFailure = errorType
	logFn()
}

// recovered logs the first accepted request after a failed one.
func (l *EventLoop) recovered(logger log.Logger) {
	if l.lastFailure != "" {
		l.lastFailure = ""
		logger.Info("event export recovered")
	}
}
