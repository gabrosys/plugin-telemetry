package builtin_test

import (
	"bytes"
	"encoding/json"
	"sort"

	"github.com/Masterminds/semver/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/pgotlp/queries"

	"github.com/gabrosys/plugin-telemetry/internal/builtin"
	"github.com/gabrosys/plugin-telemetry/test/fixture"
)

// builtinHelp is CNPG's Help text of each metric.
var builtinHelp = map[string]string{
	"cnpg_collector_pg_wal": "Total size in bytes of WAL segments in the '/var/lib/postgresql/data/pgdata/pg_wal' directory " +
		" computed as (wal_segment_size * count)",
	"cnpg_collector_pg_wal_archive_status": "Number of WAL segments in the " +
		"'/var/lib/postgresql/data/pgdata/pg_wal/archive_status' directory (ready, done)",
	"cnpg_collector_wal_records":      "Total number of WAL records generated. Only available on PG 14+",
	"cnpg_collector_wal_fpi":          "Total number of WAL full page images generated. Only available on PG 14+",
	"cnpg_collector_wal_bytes":        "Total amount of WAL generated in bytes. Only available on PG 14+",
	"cnpg_collector_wal_buffers_full": "Number of times WAL data was written to disk because WAL buffers became full. Only available on PG 14+",
	"cnpg_collector_wal_write": "Number of times WAL buffers were written out to disk via XLogWrite request." +
		" Only available on PG 14 to 17.",
	"cnpg_collector_wal_sync": "Number of times WAL files were synced to disk via issue_xlog_fsync request " +
		"(if fsync is on and wal_sync_method is either fdatasync, fsync or fsync_writethrough, otherwise zero)." +
		" Only available on PG 14 to 17.",
	"cnpg_collector_wal_write_time": "Total amount of time spent writing WAL buffers to disk via XLogWrite request, in milliseconds " +
		"(if track_wal_io_timing is enabled, otherwise zero). This includes the sync time when wal_sync_method " +
		"is either open_datasync or open_sync." +
		" Only available on PG 14 to 17.",
	"cnpg_collector_wal_sync_time": "Total amount of time spent syncing WAL files to disk via issue_xlog_fsync request, in milliseconds " +
		"(if track_wal_io_timing is enabled, fsync is on, and wal_sync_method is either fdatasync, fsync or " +
		"fsync_writethrough, otherwise zero). Only available on PG 14 to 17.",
	"cnpg_collector_sync_replicas": "Number of requested synchronous replicas (synchronous_standby_names)",
}

func defineBuiltin() map[string]queries.Definition {
	GinkgoHelper()

	defs := map[string]queries.Definition{}
	for key, q := range builtin.Queries() {
		defs[key] = queries.Define(key, q, queries.Options{MaxLabelsPerSeries: 32, MetricPrefix: "cnpg_"})
	}

	return defs
}

var _ = Describe("Queries", func() {
	It("holds the six built-in queries, each named collector", func() {
		got := builtin.Queries()
		Expect(got).To(HaveLen(6))
		for _, key := range []string{
			builtin.KeyLOPages, builtin.KeyPGWAL, builtin.KeyArchiveStatus,
			builtin.KeyStatWAL, builtin.KeyStatWAL17, builtin.KeySyncObserved,
		} {
			Expect(got).To(HaveKey(key))
			Expect(got[key].Name).To(Equal("collector"), key)
		}
	})

	It("defines without warnings and equals the golden file", func() {
		defs := defineBuiltin()
		for key, def := range defs {
			Expect(def.Warnings).To(BeEmpty(), key)
			Expect(def.Disabled).To(BeEmpty(), key)
		}

		got := marshalSummary(defs)
		Expect(string(got)).To(Equal(string(fixture.Golden(GinkgoTB(), "testdata", "builtin.golden.json", got))))
	})

	It("names every metric cnpg_collector_<column> and carries CNPG's help", func() {
		var names []string
		for key, def := range defineBuiltin() {
			Expect(def.Namespace).To(Equal("cnpg_collector"), key)
			for column, c := range def.Columns {
				if c.Role != queries.RoleValue {
					continue
				}
				Expect(c.Metric).To(Equal("cnpg_collector_"+column), key)
				Expect(c.Kind).To(Equal(queries.KindGauge), key)
				names = append(names, c.Metric)
				if want, ok := builtinHelp[c.Metric]; ok {
					Expect(c.Description).To(Equal(want), c.Metric)
				}
			}
		}
		sort.Strings(names)
		Expect(names).To(Equal([]string{
			"cnpg_collector_lo_pages", "cnpg_collector_pg_wal", "cnpg_collector_pg_wal_archive_status",
			"cnpg_collector_sync_replicas", "cnpg_collector_wal_buffers_full", "cnpg_collector_wal_bytes",
			"cnpg_collector_wal_fpi", "cnpg_collector_wal_records", "cnpg_collector_wal_sync",
			"cnpg_collector_wal_sync_time", "cnpg_collector_wal_write", "cnpg_collector_wal_write_time",
		}))
		Expect(names).To(HaveLen(12))
		Expect(builtinHelp).To(HaveLen(11))
	})

	It("pins each built-in's SQL and descriptions in a golden file", func() {
		type pinned struct {
			SQL          string            `json:"sql"`
			Descriptions map[string]string `json:"descriptions"`
		}
		got := map[string]pinned{}
		for key, def := range defineBuiltin() {
			p := pinned{SQL: def.SQL, Descriptions: map[string]string{}}
			for name, c := range def.Columns {
				p.Descriptions[name] = c.Description
			}
			got[key] = p
		}

		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		Expect(enc.Encode(got)).To(Succeed())
		Expect(out.String()).To(Equal(string(fixture.Golden(GinkgoTB(), "testdata", "builtin-sql.golden.json", out.Bytes()))))
	})

	It("makes only collector_sync_replicas primary-only", func() {
		for key, def := range defineBuiltin() {
			Expect(def.PrimaryOnly).To(Equal(key == builtin.KeySyncObserved), key)
		}
	})

	It("reads pg_settings only in collector_pg_wal", func() {
		for key, def := range defineBuiltin() {
			Expect(def.ReadsSettings).To(Equal(key == builtin.KeyPGWAL), key)
		}
	})

	It("selects the pg_stat_wal query by server version", func() {
		defs := defineBuiltin()
		Expect(defs[builtin.KeyStatWAL].RunOnServer).NotTo(BeNil())
		Expect(defs[builtin.KeyStatWAL17].RunOnServer).NotTo(BeNil())

		for version, want := range map[string][2]bool{
			"13.0.9": {false, false}, "14.0.0": {true, true}, "17.0.5": {true, true}, "18.0.7": {true, false},
			"19.0.0": {true, false},
		} {
			v := semver.MustParse(version)
			Expect(defs[builtin.KeyStatWAL].RunOnServer.Check(v)).To(Equal(want[0]), version)
			Expect(defs[builtin.KeyStatWAL17].RunOnServer.Check(v)).To(Equal(want[1]), version)
		}
	})

	It("reads the default database, except the large object query", func() {
		for key, def := range defineBuiltin() {
			if key == builtin.KeyLOPages {
				Expect(def.TargetDatabases).To(Equal([]string{"*"}))
				continue
			}
			Expect(def.TargetDatabases).To(BeEmpty(), key)
		}
	})
})

type summaryMetric struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Usage string `json:"usage"`
}

type summary struct {
	Key             string          `json:"key"`
	Namespace       string          `json:"namespace"`
	Metrics         []summaryMetric `json:"metrics"`
	Labels          []string        `json:"labels"`
	PrimaryOnly     bool            `json:"primaryOnly"`
	RunOnServer     string          `json:"runOnServer"`
	TargetDatabases []string        `json:"targetDatabases"`
	CacheSeconds    uint64          `json:"cacheSeconds"`
	Warnings        []string        `json:"warnings"`
	Disabled        string          `json:"disabled"`
}

// marshalSummary renders the definitions sorted by key, with sorted object keys, two-space indent and a final newline.
func marshalSummary(defs map[string]queries.Definition) []byte {
	GinkgoHelper()

	keys := make([]string, 0, len(defs))
	for key := range defs {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	list := make([]summary, 0, len(keys))
	for _, key := range keys {
		def := defs[key]
		s := summary{
			Key:             def.Key,
			Namespace:       def.Namespace,
			Metrics:         []summaryMetric{},
			Labels:          def.Labels,
			PrimaryOnly:     def.PrimaryOnly,
			TargetDatabases: def.TargetDatabases,
			CacheSeconds:    def.CacheSeconds,
			Warnings:        def.Warnings,
			Disabled:        def.Disabled,
		}
		if def.RunOnServer != nil {
			s.RunOnServer = def.RunOnServer.String()
		}
		for _, col := range def.Columns {
			if col.Role == queries.RoleValue {
				s.Metrics = append(s.Metrics, summaryMetric{Name: col.Metric, Kind: col.Kind.String(), Usage: string(col.Usage)})
			}
		}
		sort.Slice(s.Metrics, func(i, j int) bool { return s.Metrics[i].Name < s.Metrics[j].Name })
		list = append(list, s)
	}

	// A round trip through a generic value makes encoding/json sort the object keys.
	raw, err := json.Marshal(list)
	Expect(err).NotTo(HaveOccurred())

	var generic any
	Expect(json.Unmarshal(raw, &generic)).To(Succeed())

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	Expect(enc.Encode(generic)).To(Succeed())

	return out.Bytes()
}
