package builtin

import (
	"errors"
	"sync"
	"time"

	"github.com/gabrosys/pgotlp/engine"
	"github.com/gabrosys/pgotlp/planner"
	"github.com/gabrosys/pgotlp/queries"
	"github.com/gabrosys/pgotlp/selfmetrics"

	"github.com/gabrosys/plugin-telemetry/internal/pluginmetrics"
)

const (
	// upMetric and upHelp are CNPG's name and help for the up gauge.
	upMetric = "cnpg_collector_up"
	upHelp   = "1 if PostgreSQL is up, 0 otherwise."
	// collectorUp is CNPG's collector label of the collection that sets cnpg_collector_up.
	collectorUp = "Collect.up"
)

// Extra returns the engine's Options.Extra: cnpg_collector_up{cluster} and the collection metrics of the
// facts rounds, and Samples of the Cluster cluster returns for pod. up is absent before the first round
// and while the session role is a superuser; the collection metrics appear once a round has ended. The
// counters start when Extra is called, as the engine run that counts the rounds does.
func Extra(cluster func() (*Cluster, bool), pod, clusterName string) func(engine.Round) []queries.Sample {
	var (
		mu    sync.Mutex
		last  engine.Round // the newest round that ended; the engine reports none after a reload that idled
		start = time.Now()
	)
	return func(r engine.Round) []queries.Sample {
		mu.Lock()
		if r.Outcome != engine.RoundNone {
			last = r
		}
		ended := last
		mu.Unlock()

		var f *Facts
		if r.Outcome == engine.RoundOK {
			f = &Facts{Version: r.Facts.Version, Primary: !r.Facts.InRecovery, WALSegmentSize: r.Facts.WALSegmentSize}
		}
		c, _ := cluster()
		out := Samples(c, pod, clusterName, f)

		switch {
		case r.Outcome == engine.RoundOK:
			out = append(out, plain(upMetric, upHelp, queries.KindGauge, 1, label("cluster", clusterName)))
		case r.Outcome == engine.RoundFailed && !errors.Is(r.Err, planner.ErrSuperuser):
			out = append(out, plain(upMetric, upHelp, queries.KindGauge, 0, label("cluster", clusterName)))
		}
		if ended.Outcome == engine.RoundNone {
			return out
		}
		var lastFailed float64
		if ended.Outcome == engine.RoundFailed {
			lastFailed = 1
		}
		return append(out,
			catalogued(start, pluginmetrics.Collections, float64(r.Rounds)),
			catalogued(start, pluginmetrics.CollectionErrors, float64(r.Failures), label("collector", collectorUp)),
			catalogued(start, pluginmetrics.LastCollectionErr, lastFailed),
			catalogued(start, pluginmetrics.CollectionDuration, ended.Duration.Seconds(), label("collector", collectorUp)),
		)
	}
}

func plain(name, help string, kind queries.Kind, v float64, labels ...queries.Label) queries.Sample {
	return queries.Sample{Metric: name, Description: help, Kind: kind, Labels: labels, Value: v}
}

// catalogued is a sample of a pluginmetrics catalogue entry, which the package tests check exists; a
// counter starts at start.
func catalogued(start time.Time, name string, v float64, labels ...queries.Label) queries.Sample {
	m, _ := pluginmetrics.Lookup(name)
	if m.Instrument != selfmetrics.InstrumentCounter {
		return plain(name, m.Description, queries.KindGauge, v, labels...)
	}
	s := plain(name, m.Description, queries.KindCounter, v, labels...)
	s.Start = start
	return s
}
