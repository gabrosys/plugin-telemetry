package export

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/gabrosys/plugin-telemetry/internal/selfmetrics"
	"github.com/gabrosys/plugin-telemetry/internal/version"
)

// EventRecord is a record of an event run with the query and database it came from.
type EventRecord struct {
	Record   sdklog.Record
	Query    string
	Database string
	Size     int // computed by the caller, events.Size
}

// RunBuffer holds the records emitted with a context that carries it.
type RunBuffer struct {
	mu   sync.Mutex // guards recs
	recs []sdklog.Record
}

type runBufferKey struct{}

// WithRunBuffer returns ctx carrying a new RunBuffer, and the buffer.
func WithRunBuffer(ctx context.Context) (context.Context, *RunBuffer) {
	b := &RunBuffer{}
	return context.WithValue(ctx, runBufferKey{}, b), b
}

// Records returns the records emitted since the last call, in order, and empties the buffer. The slice is
// valid until the next Emit with the buffer.
func (b *RunBuffer) Records() []sdklog.Record {
	b.mu.Lock()
	defer b.mu.Unlock()
	recs := b.recs
	b.recs = b.recs[:0]
	return recs
}

func runBufferFrom(ctx context.Context) *RunBuffer {
	b, _ := ctx.Value(runBufferKey{}).(*RunBuffer)
	return b
}

// runProcessor clones each record emitted with a RunBuffer in its context into that buffer, and drops the others.
type runProcessor struct{}

func (runProcessor) Enabled(ctx context.Context, _ sdklog.EnabledParameters) bool {
	return runBufferFrom(ctx) != nil
}

func (runProcessor) OnEmit(ctx context.Context, r *sdklog.Record) error {
	if b := runBufferFrom(ctx); b != nil {
		b.mu.Lock()
		b.recs = append(b.recs, r.Clone())
		b.mu.Unlock()
	}
	return nil
}

func (runProcessor) Shutdown(context.Context) error { return nil }

func (runProcessor) ForceFlush(context.Context) error { return nil }

// EventPipeline gives the event records the resource and the scope of the metrics: an sdk/log record
// gets them only from the Logger that emits it.
type EventPipeline struct {
	logger log.Logger
}

// NewEventPipeline returns a pipeline whose records carry res and the scope ScopeName.
func NewEventPipeline(res *resource.Resource) *EventPipeline {
	provider := sdklog.NewLoggerProvider(
		// WithResource merges OTEL_RESOURCE_ATTRIBUTES, which ClearEnv removed at startup.
		sdklog.WithResource(res),
		sdklog.WithProcessor(runProcessor{}),
		// Explicit, so OTEL_LOGRECORD_ATTRIBUTE_* never apply.
		sdklog.WithAttributeCountLimit(-1),
		sdklog.WithAttributeValueLengthLimit(-1),
	)
	return &EventPipeline{logger: provider.Logger(ScopeName, log.WithInstrumentationVersion(version.Version))}
}

// Logger returns the Logger of the event records. Emit keeps a record only in the RunBuffer of its context.
func (p *EventPipeline) Logger() log.Logger { return p.logger }

// EventQueue holds the records waiting for export, at most maxBytes of record sizes.
type EventQueue struct {
	mu       sync.Mutex // guards recs, bytes and maxBytes
	recs     []EventRecord
	bytes    int
	maxBytes int
	stats    *selfmetrics.Stats

	sending sync.Mutex // held while an export sends from the head, so two loops never send the same records
}

// NewEventQueue returns an empty queue of at most maxBytes, which reports its bytes to stats.
func NewEventQueue(maxBytes int, stats *selfmetrics.Stats) *EventQueue {
	stats.EventQueueBytes(0)
	return &EventQueue{maxBytes: maxBytes, stats: stats}
}

// Enqueue appends recs if they all fit in the queue and reports whether it did; it adds none otherwise.
func (q *EventQueue) Enqueue(recs []EventRecord) bool {
	n := 0
	for _, r := range recs {
		n += r.Size
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.bytes+n > q.maxBytes {
		return false
	}
	if need := len(q.recs) + len(recs); need > cap(q.recs) {
		// A quarter more, so the spare slots stay within the record cost of events.Size.
		grown := make([]EventRecord, len(q.recs), max(need, len(q.recs)+len(q.recs)/4))
		copy(grown, q.recs)
		q.recs = grown
	}
	q.recs = append(q.recs, recs...)
	q.bytes += n
	q.stats.EventQueueBytes(q.bytes)
	return true
}

// SetMaxBytes makes maxBytes the cap of later Enqueue calls; the records queued stay.
func (q *EventQueue) SetMaxBytes(maxBytes int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.maxBytes = maxBytes
}

// head returns the records queued now, oldest first.
func (q *EventQueue) head() []EventRecord {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.recs[:len(q.recs):len(q.recs)]
}

// remove drops the n oldest records.
func (q *EventQueue) remove(n int) {
	if n == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.recs[:n] {
		q.bytes -= r.Size
	}
	clear(q.recs[:n])
	q.recs = q.recs[n:]
	if len(q.recs) == 0 {
		q.recs = nil
	}
	q.stats.EventQueueBytes(q.bytes)
}
