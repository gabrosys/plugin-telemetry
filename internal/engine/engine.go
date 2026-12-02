// Package engine runs the metrics engine on a Config, a settings file (FileConfig) or the Kubernetes
// source: it watches the settings and the query files, plans the queries from live facts, runs them and
// exports the results.
package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudnative-pg/machinery/pkg/log"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"k8s.io/utils/clock"

	"github.com/gabrosys/plugin-telemetry/internal/builtin"
	"github.com/gabrosys/plugin-telemetry/internal/events"
	"github.com/gabrosys/plugin-telemetry/internal/executor"
	"github.com/gabrosys/plugin-telemetry/internal/export"
	"github.com/gabrosys/plugin-telemetry/internal/latch"
	"github.com/gabrosys/plugin-telemetry/internal/pg"
	"github.com/gabrosys/plugin-telemetry/internal/planner"
	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/safe"
	"github.com/gabrosys/plugin-telemetry/internal/scheduler"
	"github.com/gabrosys/plugin-telemetry/internal/selfmetrics"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
	"github.com/gabrosys/plugin-telemetry/internal/snapshot"
	"github.com/gabrosys/plugin-telemetry/internal/version"
)

const (
	// Debounce is the time from the first change notification of a burst to the reload.
	Debounce = time.Second
	// watchRetry is the wait before a Watch that returned early is started again.
	watchRetry = 5 * time.Second
	// earlyFactsGap is the shortest time between the end of a facts round and the start of the next.
	earlyFactsGap = time.Second
	// shutdownTimeout bounds each shutdown step that can block.
	shutdownTimeout = 5 * time.Second

	// factsQuery names the facts round in errorLog.
	factsQuery = "facts"

	// upMetric and upDescription are CloudNativePG v1.30.2's (pg_collector.go:130-135), which sets no unit.
	upMetric      = "cnpg_collector_up"
	upDescription = "1 if PostgreSQL is up, 0 otherwise."
)

// errWatchEnded stands for the error of a Watch that returned nil before the engine stopped.
var errWatchEnded = errors.New("the watch ended before the engine stopped")

// errWatchPanicked stands for the error of a Watch that panicked.
var errWatchPanicked = errors.New("the watch panicked")

// errGatherPanicked stands for the error of a facts gathering that panicked.
var errGatherPanicked = errors.New("gathering the facts panicked")

// Options configure Run.
type Options struct {
	Config Config              // where the settings and the files they name are read
	Clock  clock.Clock         // nil means the real clock
	Rand   *rand.Rand          // seeds the jitter of the scheduler and the export loop; nil means a random seed
	Getenv func(string) string // reads the downward-API variables of the resource; nil means os.Getenv
}

// Run blocks until ctx ends. An invalid configuration at start or on reload is logged;
// at start the engine idles until the settings become valid, later it keeps the last good ones.
// When the Config has nothing to run (ErrNoConfiguration) the engine stops everything and idles
// until it has. When an input is not available yet (ErrNotReady) it keeps the configuration in force
// and waits.
func Run(ctx context.Context, o Options) error {
	e, err := newEngine(ctx, o, nil)
	if err != nil {
		return err
	}
	e.run(ctx)
	return nil
}

// runner runs jobs on a pool with the executor built for one set of limits.
type runner struct {
	spec   poolSpec
	limits settings.Limits
	pool   *pg.Pool
	exec   *executor.Executor
}

// poolSpec is what a pool is built from besides the limits.
type poolSpec struct {
	postgres   settings.Postgres
	maxBackoff time.Duration // the planning cycle
}

func newPoolSpec(s settings.Settings) poolSpec {
	return poolSpec{postgres: s.Postgres, maxBackoff: s.PlanInterval}
}

// eventSink is where event runs put their records, and the limits they run under.
type eventSink struct {
	pipeline *export.EventPipeline // gives the records the resource and the scope
	queue    *export.EventQueue
	limits   settings.EventLimits
}

// runQueue is the events.Queue of one run: it emits the run's records through the sink's pipeline and
// queues them all or none.
type runQueue struct {
	ctx  context.Context // the run's; Enqueue adds its buffer to it
	sink *eventSink
}

// Enqueue emits recs and queues the records the pipeline built from them, all or none.
func (q runQueue) Enqueue(recs []events.Record) bool {
	ctx, buf := export.WithRunBuffer(q.ctx)
	logger := q.sink.pipeline.Logger()
	out := make([]export.EventRecord, len(recs))
	for i := range recs {
		// One record at a time, so the buffer holds one and out is the run's only copy.
		logger.Emit(ctx, recs[i].Record)
		built := buf.Records()
		// The pipeline keeps every record emitted with a buffer; a shortfall would pair records with the wrong query.
		if len(built) != 1 {
			return false
		}
		out[i] = export.EventRecord{Record: built[0], Query: recs[i].Query, Database: recs[i].Database, Size: recs[i].Size}
	}
	return q.sink.queue.Enqueue(out)
}

// loopRun is a running export loop.
type loopRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type engine struct {
	cfg    Config
	clk    clock.Clock
	rnd    *rand.Rand // control goroutine only
	getenv func(string) string
	gather func(context.Context, settings.Settings) (planner.Facts, error)
	pod    string // POD_NAME, the instance the built-ins describe

	instance string // the instance name of the resource, see export.Instance

	stats  *selfmetrics.Stats
	store  *snapshot.Store
	reader *sdkmetric.ManualReader
	mp     *sdkmetric.MeterProvider
	sched  *scheduler.Scheduler
	plan   *replanner
	errs   errorLog
	// eventErrs is errs for event queries, whose keys are apart from the metric queries'.
	eventErrs errorLog

	up      atomic.Int64                  // 1 or 0 after the last facts round, -1 before the first
	cluster atomic.Pointer[string]        // the cluster label of upMetric; nil before a valid configuration
	facts   atomic.Pointer[builtin.Facts] // from the newest facts round; nil after a failed one
	files   atomic.Pointer[[]string]      // what the watch covers besides the settings
	events  atomic.Pointer[eventSink]     // nil without events in the settings in force
	changed chan struct{}                 // the watch saw a change
	early   chan struct{}                 // a run lost its connection

	mu      sync.Mutex // guards runner and refused, which only the control goroutine writes
	runner  *runner
	refused bool // the session role is a superuser: runJob runs nothing

	// The fields below belong to the control goroutine.
	loop          *loopRun
	eventLoop     *loopRun // nil without events in the settings in force
	factsTimer    clock.Timer
	earlyTimer    clock.Timer
	lastFacts     time.Time
	factsFailures int    // consecutive failed facts rounds the timer drove
	factsFailing  bool   // a failed facts round was logged and no round has succeeded since
	checksErr     string // the unreadable-checks error last logged; empty when the checks were readable
	idleReason    string // the ErrNoConfiguration or ErrNotReady reason last logged
}

func newEngine(ctx context.Context, o Options, gather func(context.Context, settings.Settings) (planner.Facts, error)) (*engine, error) {
	e := &engine{
		cfg:     o.Config,
		clk:     o.Clock,
		rnd:     o.Rand,
		getenv:  o.Getenv,
		gather:  gather,
		stats:   selfmetrics.NewStats(),
		store:   snapshot.New(0),
		changed: make(chan struct{}, 1),
		early:   make(chan struct{}, 1),
	}
	e.up.Store(-1)
	if e.clk == nil {
		e.clk = clock.RealClock{}
	}
	if e.rnd == nil {
		e.rnd = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) //nolint:gosec // jitter, not security
	}
	if e.getenv == nil {
		e.getenv = os.Getenv
	}
	if e.gather == nil {
		e.gather = e.gatherFacts
	}
	e.pod = e.getenv("POD_NAME")
	var err error
	if e.instance, err = export.Instance(e.getenv, os.Hostname); err != nil {
		log.FromContext(ctx).Info("naming the instance unknown", "error", err.Error())
	}

	e.reader = sdkmetric.NewManualReader(sdkmetric.WithProducer(export.NewProducer(e.store, e.clk, e.drops, e.builtins)))
	e.mp = selfmetrics.NewMeterProvider(e.reader)
	meter := e.mp.Meter(export.ScopeName, metric.WithInstrumentationVersion(version.Version))
	if err := e.instrument(meter); err != nil {
		return nil, errors.Join(err, e.mp.Shutdown(ctx))
	}

	e.sched = scheduler.New(e.clk, e.newRand(), e.runJob, e.skipped)
	e.plan = newReplanner(o.Config, e.stats, e.store, &e.errs, &e.eventErrs, e.sched.Update)
	return e, nil
}

// instrument registers the self-metrics, the Go runtime metrics and upMetric on meter's provider.
func (e *engine) instrument(meter metric.Meter) error {
	if err := selfmetrics.Register(meter, e.stats); err != nil {
		return fmt.Errorf("register self-metrics: %w", err)
	}
	if err := runtime.Start(runtime.WithMeterProvider(e.mp)); err != nil {
		return fmt.Errorf("start runtime metrics: %w", err)
	}
	_, err := meter.Int64ObservableGauge(upMetric,
		metric.WithDescription(upDescription),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			cluster, up := e.cluster.Load(), e.up.Load()
			if cluster == nil || up < 0 {
				return nil
			}
			o.Observe(up, metric.WithAttributes(attribute.String("cluster", *cluster)))
			return nil
		}))
	if err != nil {
		return fmt.Errorf("create %s: %w", upMetric, err)
	}
	return nil
}

// newRand returns a generator seeded from e.rnd. Call it on the control goroutine.
func (e *engine) newRand() *rand.Rand {
	return rand.New(rand.NewPCG(e.rnd.Uint64(), e.rnd.Uint64())) //nolint:gosec // jitter, not security
}

// run is the control goroutine: it reacts to changes, facts rounds and failed runs until ctx ends.
func (e *engine) run(ctx context.Context) {
	logger := log.FromContext(ctx)
	plain := logger.GetLogger()
	logger.Info("starting the metrics engine", "config", e.cfg.Name(), "version", version.Version)

	schedCtx, stopSched := context.WithCancel(ctx)
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		if err := e.sched.Run(schedCtx); err != nil {
			logger.Error(err, "run the scheduler")
		}
	}()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		e.watch(ctx)
	}()
	defer e.shutdown(ctx, stopSched, schedDone, watchDone)

	// A reload that panics counts an error, clears the digest and runs again a debounce later on the same input.
	reload := func() {
		if safe.Call(plain, "reload", func() { e.onChange(ctx) }) {
			e.stats.ConfigLoad(e.cfg.Name(), selfmetrics.OutcomeError, 0)
			e.plan.digest = ""
			e.notify()
		}
	}
	reload()
	var debounce clock.Timer // armed by the first change of a burst
	defer stopTimer(&debounce)
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.changed:
			if debounce == nil {
				debounce = e.clk.NewTimer(Debounce)
			}
		case <-timerC(debounce):
			debounce = nil
			reload()
		case <-timerC(e.factsTimer):
			e.onFactsTimer(ctx)
		case <-e.early:
			safe.Call(plain, "early facts request", func() { e.onEarlyFacts(ctx) })
		case <-timerC(e.earlyTimer):
			e.factsRound(ctx, false)
		}
	}
}

// watch runs the Config's watch until ctx ends, starting it again watchRetry after it returns early.
// A failing Watch is logged once per kind of failure, and once when a Watch notifies again.
func (e *engine) watch(ctx context.Context) {
	logger := log.FromContext(ctx)
	files := func() []string {
		if f := e.files.Load(); f != nil {
			return *f
		}
		return nil
	}
	var failing latch.Latch[int] // the kinds of Watch failure logged since a Watch last ran
	notify := func() {
		if failing.ClearAll() {
			logger.Info("watching the configuration again")
		}
		e.notify()
	}
	for {
		var err error
		if safe.Call(logger.GetLogger(), "watch the configuration", func() { err = e.cfg.Watch(ctx, files, notify) }) {
			err = errWatchPanicked
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errWatchEnded
		}
		t := e.clk.NewTimer(watchRetry)
		if failing.Set(watchKind(err)) {
			logger.Error(err, "watch the configuration", "restartEvery", watchRetry)
		}
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C():
		}
	}
}

// watchKind tells a panic and a Watch that ended on its own from any other error.
func watchKind(err error) int {
	switch {
	case errors.Is(err, errWatchPanicked):
		return 0
	case errors.Is(err, errWatchEnded):
		return 1
	}
	return 2
}

// shutdown stops the export loop, the scheduler, the pool, the watch and the meter provider.
func (e *engine) shutdown(ctx context.Context, stopSched context.CancelFunc, schedDone, watchDone <-chan struct{}) {
	logger := log.FromContext(ctx)
	ctx = context.WithoutCancel(ctx)
	stopTimer(&e.factsTimer)
	stopTimer(&e.earlyTimer)

	e.stopLoop()
	stopSched()
	<-schedDone
	// After the scheduler, so the last export takes the records of the last runs.
	stopRun(&e.eventLoop)
	if r := e.setRunner(nil); r != nil {
		r.pool.Close()
	}
	<-watchDone

	sctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	if err := e.mp.Shutdown(sctx); err != nil {
		logger.Error(err, "shut down the meter provider")
	}
	logger.Info("metrics engine stopped")
}

// onChange reloads the configuration and logs why it was not applied.
func (e *engine) onChange(ctx context.Context) {
	err := e.reload(ctx)
	logger := log.FromContext(ctx)
	switch {
	case err == nil:
		if e.plan.current != nil {
			e.idleReason = ""
		}
	case errors.Is(err, ErrNoConfiguration):
		if reason := err.Error(); reason != e.idleReason {
			e.idleReason = reason
			logger.Info("no configuration, waiting for one", "config", e.cfg.Name(), "reason", reason)
		}
	case errors.Is(err, ErrNotReady):
		if reason := err.Error(); reason != e.idleReason {
			e.idleReason = reason
			logger.Info("configuration not ready, waiting", "config", e.cfg.Name(), "reason", reason)
		}
	case e.plan.current == nil:
		e.idleReason = ""
		logger.Error(err, "invalid configuration, waiting for a valid one", "config", e.cfg.Name())
	default:
		e.idleReason = ""
		logger.Error(err, "invalid configuration, keeping the one in force", "config", e.cfg.Name(), "generation", e.plan.generation)
	}
}

// newExporter builds the exporter apply hands to the export loop.
var newExporter = export.NewExporter

// newLogExporter, newEventPipeline and newEventLoop build what the events export runs on.
var (
	newLogExporter   = export.NewLogExporter
	newEventPipeline = export.NewEventPipeline
	newEventLoop     = export.NewEventLoop
)

// apply sets up next in place of prev, which is nil the first time: it builds the exporter, and the events
// exporter when s has events, when their settings, their files or the resource changed, swaps the pool when
// the connection settings, the limits or the planning cycle changed, and hands each exporter to a new
// export loop. On error nothing has changed.
func (e *engine) apply(ctx context.Context, prev, next *configuration) error {
	s := next.settings
	resourceChanged := prev == nil || prev.settings.Cluster != s.Cluster || prev.settings.Namespace != s.Namespace ||
		!maps.Equal(prev.settings.ResourceAttributes, s.ResourceAttributes)
	filesChanged := prev == nil || prev.exporterDigest != next.exporterDigest
	var exp *export.Exporter
	if resourceChanged || filesChanged || prev.settings.Exporter != s.Exporter {
		var err error
		if exp, err = newExporter(ctx, s.Exporter, e.cfg.ReadFile); err != nil {
			return fmt.Errorf("create the exporter: %w", err)
		}
		// exp is still set only when a panic stops apply before the export loop takes it.
		defer func() {
			if exp != nil {
				shutdownExporter(ctx, exp)
			}
		}()
	}
	var logExp *export.LogExporter
	if s.Events != nil && (e.events.Load() == nil || resourceChanged || filesChanged || eventExport(prev.settings) != eventExport(s)) {
		var err error
		if logExp, err = newLogExporter(ctx, s, e.cfg.ReadFile); err != nil {
			return fmt.Errorf("create the events exporter: %w", err)
		}
		// logExp is still set only when a panic stops apply before the events export loop takes it.
		defer func() {
			if logExp != nil {
				shutdownLogExporter(ctx, logExp)
			}
		}()
	}

	// Nothing below fails.
	cluster := s.Cluster
	e.cluster.Store(&cluster)
	res := export.Resource(s, e.getenv, e.instance)
	e.setEvents(ctx, s, res, logExp)
	logExp = nil
	e.store.SetMaxSeriesTotal(s.Limits.MaxSeriesTotal)
	newPool := e.runner == nil || e.runner.spec != newPoolSpec(s) || e.runner.limits != s.Limits
	if newPool {
		e.swapPool(ctx, s)
	}
	if exp != nil {
		e.startLoop(ctx, res, exp, s.Exporter)
		exp = nil
	}
	if newPool {
		e.factsFailures = 0
		e.setFactsTimer(0)
	}
	return nil
}

// eventExportSpec is what the events exporter and its loop are built from besides the resource and the files.
type eventExportSpec struct {
	endpoint, protocol, compression, headersFile string
	timeout, interval                            time.Duration
	maxRecords                                   int
	tls                                          settings.TLS
}

// eventExport returns the eventExportSpec of s; the zero value without events.
func eventExport(s settings.Settings) eventExportSpec {
	ev := s.Events
	if ev == nil {
		return eventExportSpec{}
	}
	return eventExportSpec{
		endpoint: ev.Endpoint, protocol: ev.Protocol, compression: ev.Compression, headersFile: ev.HeadersFile,
		timeout: ev.Timeout, interval: ev.ExportInterval, maxRecords: ev.MaxRecordsPerRequest, tls: s.Exporter.TLS,
	}
}

// setEvents points the event runs at the events export of s, and stops it and drops its series when s
// has no events. A new events exporter logExp, nil when it is unchanged, takes a pipeline for res and a
// new export loop; the queue and its records stay across reloads.
func (e *engine) setEvents(ctx context.Context, s settings.Settings, res *resource.Resource, logExp *export.LogExporter) {
	ev := s.Events
	if ev == nil {
		if prev := e.events.Swap(nil); prev != nil {
			prev.queue.Close()
		}
		stopRun(&e.eventLoop)
		e.stats.DropEventExport()
		return
	}
	next := &eventSink{limits: ev.Limits}
	if prev := e.events.Load(); prev != nil {
		next.pipeline, next.queue = prev.pipeline, prev.queue
		next.queue.SetMaxBytes(ev.Limits.MaxQueuedBytes)
	} else {
		next.queue = export.NewEventQueue(ev.Limits.MaxQueuedBytes, e.stats)
	}
	if logExp != nil {
		// The pipeline's resource merges OTEL_RESOURCE_ATTRIBUTES, which the commands remove at startup.
		next.pipeline = newEventPipeline(res)
		stopRun(&e.eventLoop)
		l := newEventLoop(next.queue, logExp, e.clk, e.newRand(), e.stats, ev.ExportInterval, ev.MaxRecordsPerRequest)
		e.eventLoop = goRun(ctx, "run the events export loop", l.Run)
	}
	e.events.Store(next)
}

// shutdownLogExporter shuts exp down within shutdownTimeout and logs a failure.
func shutdownLogExporter(ctx context.Context, exp *export.LogExporter) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := exp.Shutdown(sctx); err != nil {
		log.FromContext(ctx).Error(err, "shut down events exporter", "otel.component.type", exp.ComponentType())
	}
}

// shutdownExporter shuts exp down within shutdownTimeout and logs a failure.
func shutdownExporter(ctx context.Context, exp *export.Exporter) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := exp.Shutdown(sctx); err != nil {
		log.FromContext(ctx).Error(err, "shut down exporter", "otel.component.type", exp.ComponentType())
	}
}

// swapPool makes a pool and an executor for s the runner and closes the old pool: it hands out no more
// connections, and the ones in use close when their runs release them.
func (e *engine) swapPool(ctx context.Context, s settings.Settings) {
	pc := PostgresConfig(s)
	pc.ReadFile = e.cfg.ReadFile
	pool := pg.NewPool(pc, s.Postgres.MaxConnections, e.clk,
		log.FromContext(ctx).GetLogger(), s.PlanInterval)
	next := &runner{
		spec:   newPoolSpec(s),
		limits: s.Limits,
		pool:   pool,
		exec:   executor.New(pool, s.Limits, e.clk),
	}
	if old := e.setRunner(next); old != nil {
		old.pool.Close()
	}
}

// setRunner makes r the runner and returns the one it replaces.
func (e *engine) setRunner(r *runner) *runner {
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.runner
	e.runner = r
	return old
}

// currentRunner returns the runner, nil without a configuration or while the session role is a superuser.
func (e *engine) currentRunner() *runner {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refused {
		return nil
	}
	return e.runner
}

// setRefused sets whether the session role is a superuser and returns the previous value.
func (e *engine) setRefused(v bool) (was bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	was, e.refused = e.refused, v
	return was
}

// teardown stops the export loop, the facts rounds and the pool.
func (e *engine) teardown() {
	stopTimer(&e.factsTimer)
	stopTimer(&e.earlyTimer)
	e.stopLoop()
	e.cluster.Store(nil)
	e.events.Store(nil)
	stopRun(&e.eventLoop)
	e.up.Store(-1)
	e.facts.Store(nil)
	e.factsFailures = 0
	e.factsFailing = false
	e.checksErr = ""
	e.setRefused(false)
	if r := e.setRunner(nil); r != nil {
		r.pool.Close()
	}
}

// PostgresConfig is the connection configuration the engine builds its pool from.
func PostgresConfig(s settings.Settings) pg.Config {
	return pg.Config{
		Host:           s.Postgres.Host,
		Port:           s.Postgres.Port,
		User:           s.Postgres.User,
		PasswordFile:   s.Postgres.PasswordFile,
		QueryTimeout:   s.Limits.QueryTimeout,
		LockTimeout:    s.Limits.LockTimeout,
		ConnectTimeout: pg.DefaultConnectTimeout,
	}
}

// startLoop replaces the export loop with one that exports through exp; the old loop shuts its exporter down.
func (e *engine) startLoop(ctx context.Context, res *resource.Resource, exp *export.Exporter, s settings.Exporter) {
	e.stopLoop()
	l := export.NewLoop(e.reader, res, e.clk, e.newRand(), e.stats, exp, s.Interval, s.MaxPointsPerRequest)
	e.loop = goRun(ctx, "run the export loop", l.Run)
}

// stopLoop stops the export loop and waits until it has shut its exporters down.
func (e *engine) stopLoop() { stopRun(&e.loop) }

// goRun runs run in a goroutine until the loopRun it returns is stopped, and logs its error as what.
func goRun(ctx context.Context, what string, run func(context.Context) error) *loopRun {
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := run(lctx); err != nil {
			log.FromContext(ctx).Error(err, what)
		}
	}()
	return &loopRun{cancel: cancel, done: done}
}

// stopRun stops *l, waits until it has returned and sets *l to nil; a nil *l is left as it is.
func stopRun(l **loopRun) {
	if *l == nil {
		return
	}
	(*l).cancel()
	<-(*l).done
	*l = nil
}

// runJob is the scheduler's RunFunc.
func (e *engine) runJob(ctx context.Context, job planner.Job) {
	r := e.currentRunner()
	if r == nil {
		return
	}
	if job.Event != nil {
		if sink := e.events.Load(); sink != nil {
			e.recordEvent(ctx, r.exec.RunEvent(ctx, job, &e.plan.windows, sink.limits), sink)
		}
		return
	}
	e.record(ctx, r.exec.Run(ctx, job))
}

// record stores the result of a run that is still planned and counts it.
func (e *engine) record(ctx context.Context, res executor.Result) {
	if ctx.Err() != nil {
		return
	}
	job := res.Job
	logger := log.FromContext(ctx).GetLogger()
	e.plan.whilePlanned(job, func(sensitive bool) {
		key := snapshot.Key{Query: job.Query, Database: job.Database}
		for reason, n := range res.Dropped {
			if n > 0 {
				e.stats.SeriesDropped(job.Query, job.Database, string(reason), n)
			}
		}

		outcome := res.Outcome
		switch outcome {
		case selfmetrics.OutcomeOK:
			err := e.store.Put(key, job.Fingerprint, res.Samples, res.Started)
			switch {
			case err == nil:
				e.errs.Succeeded(logger, job.Query, job.Database)
			case errors.Is(err, snapshot.ErrTotalCap):
				outcome = selfmetrics.OutcomeCapped
				e.store.Fail(key)
				e.stats.QueryCapped(job.Query, job.Database, len(res.Samples))
			default:
				outcome = selfmetrics.OutcomeError
				e.store.Fail(key)
				e.errs.Failed(logger, job.Query, job.Database, outcome, fmt.Errorf("store the result: %w", err), sensitive)
			}
		case selfmetrics.OutcomeCapped:
			e.store.Fail(key)
			e.stats.QueryCapped(job.Query, job.Database, res.WouldBe)
		case selfmetrics.OutcomeSkipped:
			// A run caught in a pool swap keeps the entry of the run before it; one without a slot in time
			// stops the export like a timeout and is logged; one that found a superuser role stops it too.
			switch {
			case errors.Is(res.Err, planner.ErrSuperuser):
				// The facts round it asks for does the refusal and its log line.
				e.store.Fail(key)
				e.requestFacts()
			case errors.Is(res.Err, pg.ErrNoSlot):
				e.store.Fail(key)
				e.errs.Failed(logger, job.Query, job.Database, outcome, res.Err, sensitive)
			}
		case selfmetrics.OutcomeError, selfmetrics.OutcomeTimeout, selfmetrics.OutcomeDenied:
			e.store.Fail(key)
			if res.Err != nil {
				e.errs.Failed(logger, job.Query, job.Database, outcome, res.Err, sensitive)
			}
		}
		if res.ConnectionLost {
			e.requestFacts()
		}
		e.stats.QueryRun(job.Query, job.Database, outcome, res.Duration, res.Started)
		e.stats.Series(e.store.Series())
	})
}

// recordEvent counts the result of an event run that is still planned on the window it began on, moves
// that window past an ok or capped run and hands that run's records to sink's queue.
func (e *engine) recordEvent(ctx context.Context, res executor.Result, sink *eventSink) {
	if ctx.Err() != nil {
		return
	}
	job := res.Job
	logger := log.FromContext(ctx).GetLogger()
	e.plan.whileEventPlanned(job, func(sensitive bool) {
		switch res.Outcome {
		case selfmetrics.OutcomeOK, selfmetrics.OutcomeCapped:
			// A false predicate reads no window; a window replaced in flight belongs to a job counted anew.
			if res.Event != nil && !e.plan.windows.Finish(res.Event, runQueue{ctx: ctx, sink: sink}, sink.limits.MaxOverlapHashes, e.stats) {
				return
			}
			e.eventErrs.Succeeded(logger, job.Query, job.Database)
		case selfmetrics.OutcomeSkipped:
			switch {
			case errors.Is(res.Err, planner.ErrSuperuser):
				e.requestFacts()
			case errors.Is(res.Err, pg.ErrNoSlot):
				e.eventErrs.Failed(logger, job.Query, job.Database, res.Outcome, res.Err, sensitive)
			}
		case selfmetrics.OutcomeError, selfmetrics.OutcomeTimeout, selfmetrics.OutcomeDenied:
			if res.Err != nil {
				e.eventErrs.Failed(logger, job.Query, job.Database, res.Outcome, res.Err, sensitive)
			}
		}
		if res.ConnectionLost {
			e.requestFacts()
		}
		e.stats.EventRun(job.Query, job.Database, res.Outcome, res.Started)
	})
}

// skipped is the scheduler's SkipFunc. It only counts: the slow run it follows has just stored its result.
func (e *engine) skipped(job planner.Job, missed int) {
	if job.Event != nil {
		e.plan.whileEventPlanned(job, func(bool) {
			now := e.clk.Now()
			for range missed {
				e.stats.EventRun(job.Query, job.Database, selfmetrics.OutcomeSkipped, now)
			}
		})
		return
	}
	e.plan.whilePlanned(job, func(bool) {
		now := e.clk.Now()
		for range missed {
			e.stats.QueryRun(job.Query, job.Database, selfmetrics.OutcomeSkipped, 0, now)
		}
	})
}

// drops counts the series the producer dropped, by query, database and reason.
func (e *engine) drops(dropped map[snapshot.Key]map[queries.DropReason]int) {
	for k, reasons := range dropped {
		for reason, n := range reasons {
			e.stats.SeriesDropped(k.Query, k.Database, string(reason), n)
		}
	}
}

// requestFacts asks the control goroutine for an early facts round.
func (e *engine) requestFacts() {
	select {
	case e.early <- struct{}{}:
	default:
	}
}

// onEarlyFacts runs a facts round now, or once earlyFactsGap has passed since the last one.
func (e *engine) onEarlyFacts(ctx context.Context) {
	if e.earlyTimer != nil {
		return
	}
	if wait := e.factsGapLeft(); wait > 0 {
		e.earlyTimer = e.clk.NewTimer(wait)
		return
	}
	e.factsRound(ctx, false)
}

// onFactsTimer runs the timed facts round, or arms the timer again for what is left of earlyFactsGap.
func (e *engine) onFactsTimer(ctx context.Context) {
	if wait := e.factsGapLeft(); wait > 0 {
		e.setFactsTimer(wait)
		return
	}
	e.factsRound(ctx, true)
}

// factsGapLeft is how long until earlyFactsGap has passed since the last facts round ended.
func (e *engine) factsGapLeft() time.Duration {
	return e.lastFacts.Add(earlyFactsGap).Sub(e.clk.Now())
}

// factsRound runs one facts round and sets lastFacts at its end. A round that panics counts as a failed
// one: upMetric is 0, the built-ins lose the facts and, when the timer drove it, the timer is armed again
// with the backoff. A round that fails while ctx is done leaves upMetric, the facts, the collection
// metrics, the timers and the failure count as they were.
func (e *engine) factsRound(ctx context.Context, timed bool) {
	defer func() { e.lastFacts = e.clk.Now() }()
	before := e.factsFailures
	if !safe.Call(log.FromContext(ctx).GetLogger(), "facts round", func() { e.gatherRound(ctx, timed) }) {
		return
	}
	// The round may have reset the count before it panicked.
	e.factsFailures = before
	if ctx.Err() != nil {
		return
	}
	e.setUp(false)
	e.facts.Store(nil)
	if cur := e.plan.current; timed && cur != nil {
		e.factsFailures++
		e.setFactsTimer(factsWait(e.factsFailures, cur.settings.PlanInterval))
	}
}

// gatherRound gathers the facts (a panic in gather fails the round), records the collection, keeps the
// facts for the built-ins, sets upMetric, replans when the facts changed and schedules the next round: a
// planning cycle after a success, sooner with backoff after a failure of a round the timer drove (timed). A
// failed early round leaves the timer as it is.
func (e *engine) gatherRound(ctx context.Context, timed bool) {
	stopTimer(&e.earlyTimer)
	cur := e.plan.current
	if cur == nil || e.runner == nil {
		return
	}
	s := cur.settings
	logger := log.FromContext(ctx)

	var facts planner.Facts
	var err error
	start := e.clk.Now()
	if safe.Call(logger.GetLogger(), "gather facts", func() { facts, err = e.gather(ctx, s) }) {
		err = errGatherPanicked
	}
	took := e.clk.Since(start)
	if err != nil && ctx.Err() != nil {
		return
	}
	// A round that returns early or panics before its last statement counts as failed.
	failed := true
	defer func() { e.stats.Collection(failed, took) }()
	if err != nil {
		e.facts.Store(nil)
		if errors.Is(err, planner.ErrSuperuser) {
			e.refuse(ctx, cur, facts.Checks)
			return
		}
		if timed {
			e.factsFailures++
			e.setFactsTimer(factsWait(e.factsFailures, s.PlanInterval))
		}
		e.setUp(false)
		if !e.factsFailing {
			e.factsFailing = true
			logger.Error(err, "gather facts", "database", s.Postgres.Database)
		}
		return
	}
	e.setRefused(false)
	e.errs.Succeeded(logger.GetLogger(), factsQuery, s.Postgres.Database)
	e.facts.Store(&builtin.Facts{Version: facts.Version, Primary: !facts.InRecovery, WALSegmentSize: facts.WALSegmentSize})
	e.factsFailures = 0
	e.setFactsTimer(s.PlanInterval)
	if e.factsFailing {
		e.factsFailing = false
		logger.Info("gathered facts again", "database", s.Postgres.Database)
	}
	e.setUp(true)
	e.stats.SetChecks(facts.Checks)
	e.logChecks(logger, facts.ChecksErr)
	e.plan.setFacts(ctx, facts)
	failed = false
}

// refuse handles a facts round that found a superuser session role: cnpg_collector_up is unreported and
// checks (the superuser one) are exported, then, when the refusal starts, the runner stops running jobs, the
// plan is empty, the pool is new (the old one closes at once) and an early facts request from a run that
// found the role is dropped, since this round answers it. No facts are kept. The next round comes after a
// planning cycle, with no backoff.
func (e *engine) refuse(ctx context.Context, cur *configuration, checks map[string]bool) {
	s := cur.settings
	logger := log.FromContext(ctx).GetLogger()
	e.up.Store(-1)
	e.stats.SetChecks(checks)
	if !e.setRefused(true) {
		e.plan.refuse(ctx)
		e.swapPool(ctx, s)
		select {
		case <-e.early:
		default:
		}
	}
	e.factsFailures = 0
	e.setFactsTimer(s.PlanInterval)
	err := fmt.Errorf("%w: %s; no query runs until the role is not a superuser", planner.ErrSuperuser, s.Postgres.User)
	e.errs.Failed(logger, factsQuery, s.Postgres.Database, selfmetrics.OutcomeDenied, err, false)
}

// logChecks logs unreadable live checks when their error appears or changes, and once when they are readable again.
func (e *engine) logChecks(logger log.Logger, err error) {
	switch {
	case err != nil:
		if text := err.Error(); text != e.checksErr {
			e.checksErr = text
			logger.Info("some live checks could not be read", "error", text)
		}
	case e.checksErr != "":
		e.checksErr = ""
		logger.Info("live checks readable again")
	}
}

// builtins is the producer's extra: the built-ins of the Cluster the Config watches and of the
// newest facts; none before a valid configuration.
func (e *engine) builtins() []queries.Sample {
	cluster := e.cluster.Load()
	if cluster == nil {
		return nil
	}
	c, _ := e.cfg.Cluster()
	return builtin.Samples(c, e.pod, *cluster, e.facts.Load())
}

// setUp records the outcome of a facts round for upMetric.
func (e *engine) setUp(ok bool) {
	var up int64
	if ok {
		up = 1
	}
	e.up.Store(up)
}

// FactsTimeout bounds a whole facts round: waiting for one run to free a connection, connecting, and the
// facts queries.
func FactsTimeout(l settings.Limits) time.Duration {
	return pg.DefaultConnectTimeout + 2*executor.RunTimeout(l)
}

// gatherFacts reads the facts from PostgreSQL through the runner's pool. Call it on the control goroutine.
func (e *engine) gatherFacts(ctx context.Context, s settings.Settings) (planner.Facts, error) {
	ctx, cancel := context.WithTimeout(ctx, FactsTimeout(s.Limits))
	defer cancel()
	// factsWait and earlyFactsGap already space the rounds, so they skip the pool's backoff.
	conn, release, err := e.runner.pool.AcquireNow(ctx, s.Postgres.Database)
	if err != nil {
		return planner.Facts{}, fmt.Errorf("acquire a connection: %w", err)
	}
	facts, err := planner.GatherFacts(ctx, conn, e.runner.pool.Guard())
	release()
	if err != nil {
		return facts, fmt.Errorf("gather facts: %w", err)
	}
	return facts, nil
}

// factsWait is the wait before the next facts round after failures consecutive failed ones:
// planInterval after a success, else 1s, 2s, 4s ... capped at planInterval.
func factsWait(failures int, planInterval time.Duration) time.Duration {
	if failures == 0 {
		return planInterval
	}
	return pg.BackoffDelay(failures-1, planInterval)
}

func (e *engine) setFactsTimer(d time.Duration) {
	stopTimer(&e.factsTimer)
	e.factsTimer = e.clk.NewTimer(d)
}

func stopTimer(t *clock.Timer) {
	if *t != nil {
		(*t).Stop()
		*t = nil
	}
}

func timerC(t clock.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C()
}

// notify tells the control goroutine that the watch saw a change; it reloads Debounce after the first of a burst.
func (e *engine) notify() {
	select {
	case e.changed <- struct{}{}:
	default:
	}
}
