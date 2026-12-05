package builtin_test

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/gabrosys/pgotlp/engine"
	"github.com/gabrosys/pgotlp/planner"
	"github.com/gabrosys/pgotlp/queries"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/builtin"
)

var _ = Describe("Extra", func() {
	noCluster := func() (*builtin.Cluster, bool) { return nil, false }
	ok := engine.Round{
		Outcome: engine.RoundOK, Duration: 250 * time.Millisecond, Rounds: 3, Failures: 1,
		Facts: planner.Facts{Version: *semver.MustParse("18.0.7"), WALSegmentSize: 16777216},
	}
	failed := engine.Round{Outcome: engine.RoundFailed, Err: errors.New("refused"), Duration: time.Second, Rounds: 4, Failures: 2}

	kindOf := func(samples []queries.Sample, name string) queries.Kind {
		for _, s := range samples {
			if s.Metric == prefix+name {
				return s.Kind
			}
		}
		Fail("no sample " + name)
		return 0
	}

	It("reports nothing before a round has ended", func() {
		Expect(builtin.Extra(noCluster, podName, clusterName)(engine.Round{})).To(BeEmpty())
	})

	It("reports up 1, the collection metrics and postgres_version after a round that read the facts", func() {
		got := builtin.Extra(noCluster, podName, clusterName)(ok)
		Expect(value(got, "up", "cluster", clusterName)).To(Equal(1.0))
		Expect(value(got, "collections_total")).To(Equal(3.0))
		Expect(value(got, "collection_errors_total", "collector", "Collect.up")).To(Equal(1.0))
		Expect(value(got, "last_collection_error")).To(Equal(0.0))
		Expect(value(got, "collection_duration_seconds", "collector", "Collect.up")).To(Equal(0.25))
		Expect(value(got, "postgres_version", "cluster", clusterName, "full", "18.7")).To(Equal(18.7))
		Expect(kindOf(got, "collections_total")).To(Equal(queries.KindCounter))
		Expect(kindOf(got, "collection_errors_total")).To(Equal(queries.KindCounter))
		Expect(kindOf(got, "up")).To(Equal(queries.KindGauge))
	})

	It("starts the counters when Extra is built, and gauges at no time", func() {
		before := time.Now()
		extra := builtin.Extra(noCluster, podName, clusterName)
		after := time.Now()
		var starts []time.Time
		for _, s := range append(extra(ok), extra(failed)...) {
			if s.Kind == queries.KindGauge {
				Expect(s.Start.IsZero()).To(BeTrue(), s.Metric)
				continue
			}
			starts = append(starts, s.Start)
		}
		Expect(starts).To(HaveLen(4))
		for _, start := range starts {
			Expect(start).To(Equal(starts[0]))
		}
		Expect(starts[0]).To(BeTemporally(">=", before))
		Expect(starts[0]).To(BeTemporally("<=", after))
	})

	It("reports up 0 and the failure after a failed round, without the facts", func() {
		got := builtin.Extra(noCluster, podName, clusterName)(failed)
		Expect(value(got, "up", "cluster", clusterName)).To(Equal(0.0))
		Expect(value(got, "last_collection_error")).To(Equal(1.0))
		Expect(value(got, "collection_errors_total", "collector", "Collect.up")).To(Equal(2.0))
		Expect(value(got, "collection_duration_seconds", "collector", "Collect.up")).To(Equal(1.0))
		absent(got, "postgres_version", "cluster", clusterName, "full", "18.7")
	})

	It("leaves up out while the session role is a superuser, and counts the round", func() {
		refused := failed
		refused.Err = fmt.Errorf("%w: monitor", planner.ErrSuperuser)
		got := builtin.Extra(noCluster, podName, clusterName)(refused)
		absent(got, "up", "cluster", clusterName)
		Expect(value(got, "collections_total")).To(Equal(4.0))
		Expect(value(got, "last_collection_error")).To(Equal(1.0))
	})

	It("keeps the newest ended round's figures after a reload that reports none", func() {
		extra := builtin.Extra(noCluster, podName, clusterName)
		extra(failed)
		got := extra(engine.Round{Rounds: 4, Failures: 2})
		absent(got, "up", "cluster", clusterName)
		Expect(value(got, "collections_total")).To(Equal(4.0))
		Expect(value(got, "last_collection_error")).To(Equal(1.0))
		Expect(value(got, "collection_duration_seconds", "collector", "Collect.up")).To(Equal(1.0))
	})

	It("adds the Cluster's samples for the pod", func() {
		c := &builtin.Cluster{}
		c.Name = clusterName
		got := builtin.Extra(func() (*builtin.Cluster, bool) { return c, true }, podName, clusterName)(ok)
		Expect(value(got, "fencing_on")).To(Equal(0.0))
		Expect(math.IsNaN(value(got, "pg_wal", "value", "volume_size"))).To(BeTrue())
	})
})
