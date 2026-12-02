//go:build e2e

package measure_test

import (
	"fmt"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gabrosys/plugin-telemetry/api/v1alpha1"
	"github.com/gabrosys/plugin-telemetry/internal/metadata"
	"github.com/gabrosys/plugin-telemetry/internal/podpatch"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
	"github.com/gabrosys/plugin-telemetry/test/e2e/framework"
	"github.com/gabrosys/plugin-telemetry/test/e2e/otlp"
)

const (
	eventSetName  = "events"
	eventEnvName  = "events-unreachable"
	eventPayload  = 1024 // bytes of each row's payload; a record is about 1.1 KB of JSON
	eventHeld     = 900  // rows read before the pause, under maxBytesPerRun
	eventTotal    = 1100 // rows in all, over maxBytesPerRun, so the run is capped
	eventPause    = 2    // seconds each run holds its eventHeld rows
	unreachableTo = "http://127.0.0.1:1/v1/logs"

	queueBytes   = "cnpg_otel_event_queue_bytes"
	eventDropped = "cnpg_otel_event_records_dropped_total"
	eventRunsSum = "cnpg_otel_event_runs_total"
)

// eventsMeasurement is events-<cnpg>.json.
type eventsMeasurement struct {
	CNPGVersion           string         `json:"cnpgVersion"`
	MaxQueuedBytes        int            `json:"maxQueuedBytes"`
	MaxBytesPerRun        int            `json:"maxBytesPerRun"`
	MaxConnections        int            `json:"maxConnections"`
	Series                float64        `json:"series"`
	QueueBytes            framework.Stat `json:"queueBytes"`
	QueueFullDrops        float64        `json:"queueFullDrops"`
	CappedRuns            float64        `json:"cappedRuns"`
	WorkingSetBytes       framework.Stat `json:"workingSetBytes"`
	RSSBytes              framework.Stat `json:"rssBytes"`
	Samples               int            `json:"samples"`
	WorkingSetSeries      []uint64       `json:"workingSetSeries"`
	RSSSeries             []uint64       `json:"rssSeries"`
	RestartsBefore        int32          `json:"restartsBefore"`
	RestartsAfter         int32          `json:"restartsAfter"`
	LastTerminationReason string         `json:"lastTerminationReason"`
}

// eventSQL returns eventTotal rows stamped just below the window's upper bound; the rows after the first
// eventHeld come after a pause, so each run holds nearly maxBytesPerRun for the pause and is then capped.
func eventSQL() string {
	row := "$2::timestamptz - i * interval '1 microsecond' AS ts, i AS n, repeat('x', " + strconv.Itoa(eventPayload) + ") AS payload"
	return fmt.Sprintf("SELECT %s FROM generate_series(1, %d) AS i WHERE $1::timestamptz < $2::timestamptz "+
		"UNION ALL SELECT %s FROM pg_sleep(%d), generate_series(%d, %d) AS i",
		row, eventHeld, row, eventPause, eventHeld+1, eventTotal)
}

// eventSet is an EventQuerySet of n queries that each run every second.
func eventSet(namespace string, n int) *v1alpha1.EventQuerySet {
	queries := map[string]v1alpha1.EventQuery{}
	for i := range n {
		queries[fmt.Sprintf("burst_%d", i+1)] = v1alpha1.EventQuery{
			Query:           eventSQL(),
			TimestampColumn: "ts",
			Interval:        metav1.Duration{Duration: time.Second},
			Tolerance:       metav1.Duration{Duration: 0},
		}
	}
	set := &v1alpha1.EventQuerySet{Spec: v1alpha1.EventQuerySetSpec{Queries: queries}}
	set.Namespace, set.Name = namespace, eventSetName

	return set
}

var _ = Describe("the telemetry container at maxSeriesTotal 50000 with a full event queue", Ordered, func() {
	It("stays below the default sidecar memory limit with maxConnections event runs at maxBytesPerRun", func(ctx SpecContext) {
		limits := settings.DefaultEvents().Limits
		connections := settings.Defaults().Postgres.MaxConnections
		params, err := podpatch.ParseParams(nil)
		Expect(err).NotTo(HaveOccurred())
		sidecarMemory := params.Params.Memory.Value()
		env, out, c, cfg := measureEnv(ctx)

		ns, err := framework.CreateNamespace(ctx, c, "measure-events")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			Expect(framework.DeleteNamespace(ctx, c, ns.Name, statePoll)).To(Succeed())
		}, NodeTimeout(4*time.Minute))

		// The metrics go to the collector and the events to a closed port, so the event queue fills and stays full.
		exporter := measuredExporter(ns.Name)
		metricsURL := exporter.Spec.Exporter.Endpoint + "/v1/metrics"
		exporter.Spec.Exporter.Endpoint = ""
		Expect(c.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: eventEnvName},
			Data: map[string]string{
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": metricsURL,
				"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":    unreachableTo,
			},
		})).To(Succeed())
		exporter.Spec.EnvFrom = &v1alpha1.EnvFromSource{ConfigMap: &v1alpha1.LocalObjectReference{Name: eventEnvName}}
		exporter.Spec.Metrics.QuerySets = []string{"synthetic"}
		exporter.Spec.Events.QuerySets = []string{eventSetName}
		Expect(c.Create(ctx, syntheticSet(ns.Name))).To(Succeed())
		Expect(c.Create(ctx, eventSet(ns.Name, connections))).To(Succeed())
		Expect(c.Create(ctx, exporter)).To(Succeed())
		key := client.ObjectKey{Namespace: ns.Name, Name: "events"}
		Expect(c.Create(ctx, framework.PeerCluster(ns.Name, key.Name, env.PostgresImage))).To(Succeed())
		Eventually(func(ctx SpecContext) (bool, error) {
			return framework.ClusterReady(ctx, c, key)
		}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(statePoll).Should(BeTrue(), "cluster ready")

		// A run that doesn't fit is dropped whole, so a full queue holds more than maxQueuedBytes - maxBytesPerRun.
		fullFrom := float64(limits.MaxQueuedBytes - limits.MaxBytesPerRun)
		podKey := types.NamespacedName{Namespace: ns.Name, Name: key.Name + "-1"}
		reader := framework.NewCollectorReader(cfg)
		Eventually(func(g Gomega, ctx SpecContext) {
			lines, err := reader.Since(ctx, time.Time{})
			g.Expect(err).NotTo(HaveOccurred())
			lines = otlp.ForResource(lines, "k8s.pod.name", podKey.Name)
			series, ok := otlp.Last(lines, "cnpg_otel_series", nil)
			g.Expect(ok).To(BeTrue(), "cnpg_otel_series")
			g.Expect(series.Value).To(BeNumerically(">=", seriesFloor), "series")
			queued, ok := otlp.Last(lines, queueBytes, nil)
			g.Expect(ok).To(BeTrue(), queueBytes)
			g.Expect(queued.Value).To(BeNumerically(">", fullFrom), "queued bytes")
			g.Expect(otlp.Matching(otlp.Points(lines, eventDropped), map[string]string{"reason": "queue_full"})).NotTo(BeEmpty(), "queue_full drops")
			g.Expect(otlp.Matching(otlp.Points(lines, eventRunsSum), map[string]string{"outcome": "capped"})).NotTo(BeEmpty(), "capped runs")
		}).WithContext(ctx).WithTimeout(10*time.Minute).WithPolling(statePoll).Should(Succeed(), "series and a full queue")
		Expect(framework.WaitUntil(ctx, time.Now().Add(seriesWarmupExtra))).To(Succeed())

		var pod corev1.Pod
		Expect(c.Get(ctx, podKey, &pod)).To(Succeed())
		before := framework.SidecarRestarts(&pod)

		start := time.Now()
		readings, sampleErr := framework.SampleUsage(ctx, cfg, []types.NamespacedName{podKey}, metadata.SidecarContainerName, usageEvery, usageWindow)
		Expect(c.Get(ctx, podKey, &pod)).To(Succeed())

		lines, err := reader.Since(ctx, start)
		Expect(err).NotTo(HaveOccurred())
		lines = otlp.ForResource(lines, "k8s.pod.name", podKey.Name)
		m := eventsMeasurement{
			CNPGVersion: env.CNPGVersion, MaxQueuedBytes: limits.MaxQueuedBytes, MaxBytesPerRun: limits.MaxBytesPerRun, MaxConnections: connections,
			QueueFullDrops: counterDelta(lines, eventDropped, map[string]string{"reason": "queue_full"}),
			CappedRuns:     counterDelta(lines, eventRunsSum, map[string]string{"outcome": "capped"}),
			Samples:        len(readings), RestartsBefore: before, RestartsAfter: framework.SidecarRestarts(&pod),
			LastTerminationReason: sidecarTermination(&pod),
		}
		if series, ok := otlp.Last(lines, "cnpg_otel_series", nil); ok {
			m.Series = series.Value
		}
		var queued []uint64
		for _, p := range otlp.Points(lines, queueBytes) {
			queued = append(queued, uint64(p.Value))
		}
		if len(queued) > 0 {
			m.QueueBytes = framework.StatOf(queued)
		}
		for _, u := range readings {
			m.WorkingSetSeries = append(m.WorkingSetSeries, u.WorkingSet)
			m.RSSSeries = append(m.RSSSeries, u.RSS)
		}
		if len(readings) > 0 {
			m.WorkingSetBytes, m.RSSBytes = framework.StatOf(m.WorkingSetSeries), framework.StatOf(m.RSSSeries)
		}

		writeMeasurement(out, "events", env.CNPGVersion, m)

		Expect(sampleErr).NotTo(HaveOccurred(), "sampling usage")
		// The queue stayed full and the runs kept hitting maxBytesPerRun over the window.
		Expect(queued).NotTo(BeEmpty(), queueBytes)
		Expect(float64(m.QueueBytes.Min)).To(BeNumerically(">", fullFrom), "least queued bytes")
		Expect(m.QueueFullDrops).To(BeNumerically(">", 0), "queue_full drops")
		Expect(m.CappedRuns).To(BeNumerically(">", 0), "capped runs")
		Expect(m.WorkingSetBytes.Max).To(BeNumerically("<", float64(sidecarMemory)), "max working set")
		Expect(m.RestartsAfter).To(Equal(m.RestartsBefore), "sidecar restarts")
		Expect(m.LastTerminationReason).NotTo(Equal("OOMKilled"), "last termination reason")
	}, SpecTimeout(30*time.Minute))
})
