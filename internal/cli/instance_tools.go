package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudnative-pg/machinery/pkg/log"
	"github.com/gabrosys/pgotlp/engine"
	"github.com/gabrosys/pgotlp/events"
	"github.com/gabrosys/pgotlp/executor"
	"github.com/gabrosys/pgotlp/pg"
	"github.com/gabrosys/pgotlp/planner"
	"github.com/gabrosys/pgotlp/queries"
	"github.com/gabrosys/pgotlp/selfmetrics"
	"github.com/gabrosys/pgotlp/settings"
	"github.com/gabrosys/pgotlp/sources"
	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/attribute"
	"go.yaml.in/yaml/v4"

	"github.com/gabrosys/plugin-telemetry/internal/builtin"
	"github.com/gabrosys/plugin-telemetry/internal/sidecar"
)

const absent = "-"

// config is a loaded configuration: the settings, the merged sources and their definitions.
type config struct {
	read      sources.ReadFile
	settings  settings.Settings
	result    sources.Result
	defs      []queries.Definition // in the order of result.Entries
	events    sources.EventResult
	eventDefs []events.Definition // in the order of events.Entries
	attrs     map[string]string   // the resource attributes of the settings; Kubernetes mode only
}

func loadConfig(cfg engine.Config) (*config, error) {
	s, _, err := cfg.Settings()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	res := sources.NewLoader(cfg.ReadFile, s.Sources, cfg.Sensitive, builtin.Queries()).Load()
	var eventFiles []string
	if s.Events != nil {
		eventFiles = s.Events.Sources
	}
	ev := sources.NewEventLoader(cfg.ReadFile, eventFiles, cfg.Sensitive).Load()

	c := &config{
		read: cfg.ReadFile, settings: s, result: res, defs: engine.Definitions(cfg, s, res, []string{sidecar.ReservedPrefix}),
		events: ev, eventDefs: engine.EventDefinitions(cfg, ev),
	}
	if a, ok := cfg.(interface{ ResourceAttributes() map[string]string }); ok {
		c.attrs = a.ResourceAttributes()
	}

	return c, nil
}

// statuses lists the load outcome of every metric and event query source.
func (c *config) statuses() []sources.Status {
	return slices.Concat(c.result.Status, c.events.Status)
}

func (c *config) keys() []string {
	keys := make([]string, 0, len(c.defs))
	for i := range c.defs {
		keys = append(keys, c.defs[i].Key)
	}

	return keys
}

// toolCommand is a subcommand that opens the configuration named by *config and runs run on it.
func toolCommand(use, short string, config *string, run func(context.Context, io.Writer, func(context.Context) (engine.Config, error)) error) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			open, err := openFunc(*config)
			if err != nil {
				return err
			}

			return run(cmd.Context(), cmd.OutOrStdout(), open)
		},
	}
}

// finding writes "<level> <source> <query>: <message>", one line per line of message.
func finding(w io.Writer, level, source, query, message string) error {
	for _, line := range strings.Split(strings.TrimSpace(message), "\n") {
		if _, err := fmt.Fprintf(w, "%s %s %s: %s\n", level, source, query, line); err != nil {
			return fmt.Errorf("write finding: %w", err)
		}
	}

	return nil
}

func validate(ctx context.Context, w io.Writer, open func(context.Context) (engine.Config, error)) error {
	errCount := 0
	report := func(level, source, query, message string) error {
		if level == "error" {
			errCount++
		}

		return finding(w, level, source, query, message)
	}

	c, err := openConfig(ctx, open)
	if err != nil {
		if rerr := report("error", absent, absent, err.Error()); rerr != nil {
			return rerr
		}

		return fmt.Errorf("the configuration has %d error(s)", errCount)
	}

	for _, st := range c.statuses() {
		if st.Outcome == sources.OutcomeOK {
			continue
		}
		level := "error"
		if st.Outcome == sources.OutcomeMissing {
			level = "warning"
		}
		if err := report(level, st.Source, absent, fmt.Sprint(st.Err)); err != nil {
			return err
		}
	}
	definition := func(d *queries.Definition, source string) error {
		for _, warning := range d.Warnings {
			if err := report("warning", source, d.Key, warning); err != nil {
				return err
			}
		}
		if d.Disabled != "" {
			return report("warning", source, d.Key, "disabled: "+d.Disabled)
		}
		return nil
	}
	for i := range c.defs {
		if err := definition(&c.defs[i], c.result.Entries[i].Source); err != nil {
			return err
		}
	}
	for i := range c.eventDefs {
		if err := definition(&c.eventDefs[i].Definition, c.events.Entries[i].Source); err != nil {
			return err
		}
	}
	for _, warning := range c.settings.Warnings(c.keys()) {
		if err := report("warning", absent, absent, warning); err != nil {
			return err
		}
	}
	if errCount > 0 {
		return fmt.Errorf("the configuration has %d error(s)", errCount)
	}

	return nil
}

func openConfig(ctx context.Context, open func(context.Context) (engine.Config, error)) (*config, error) {
	cfg, err := open(ctx)
	if err != nil {
		return nil, err
	}

	return loadConfig(cfg)
}

// connect opens a pool and gathers the facts from the default database. The caller closes the pool.
func connect(ctx context.Context, c *config) (*pg.Pool, planner.Facts, error) {
	s := c.settings
	pc := engine.PostgresConfig(s)
	pc.ReadFile = c.read
	pool := pg.NewPool(pc, s.Postgres.MaxConnections, slog.New(logr.ToSlogHandler(log.FromContext(ctx).GetLogger())), 0)
	ctx, cancel := context.WithTimeout(ctx, engine.FactsTimeout(s.Limits))
	defer cancel()
	conn, release, err := pool.AcquireNow(ctx, s.Postgres.Database)
	if err != nil {
		pool.Close()
		return nil, planner.Facts{}, fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	facts, err := planner.GatherFacts(ctx, conn, pool.Guard())
	release()
	if err != nil {
		pool.Close()
		return nil, planner.Facts{}, fmt.Errorf("gather facts: %w", err)
	}

	return pool, facts, nil
}

func runTest(ctx context.Context, w io.Writer, open func(context.Context) (engine.Config, error)) error {
	c, err := openConfig(ctx, open)
	if err != nil {
		return err
	}
	clearEnv(ctx)
	pool, facts, err := connect(ctx, c)
	if err != nil {
		return err
	}
	defer pool.Close()

	plan := planner.Build(c.defs, c.settings, facts)
	eventPlan := planner.BuildEvents(c.eventDefs, c.settings, facts)
	exec := executor.New(pool, c.settings.Limits)

	var (
		samples []queries.Sample
		records []events.Record
		drops   []string
		failed  []string
	)
	for _, st := range c.statuses() {
		if st.Outcome != sources.OutcomeOK {
			failed = append(failed, fmt.Sprintf("%s: %v", st.Source, st.Err))
		}
	}
	for _, job := range plan.Jobs {
		res := exec.Run(ctx, job)
		if res.Outcome != selfmetrics.OutcomeOK {
			failed = append(failed, fmt.Sprintf("%s %s: %s", job.Query, job.Database, outcomeMessage(res)))
			continue
		}
		samples = append(samples, res.Samples...)
	}
	// A fresh window state makes each event run a first run.
	var windows events.Windows
	planned := make(map[events.Key]string, len(eventPlan.Jobs))
	for _, job := range eventPlan.Jobs {
		planned[events.Key{Query: job.Query, Database: job.Database}] = job.Fingerprint
	}
	windows.Plan(planned)
	for _, job := range eventPlan.Jobs {
		res := exec.RunEvent(ctx, job, &windows, c.settings.Events.Limits)
		if res.Event != nil {
			records = append(records, res.Event.Records...)
			if l := dropLine(res.Event.Dropped); l != "" {
				drops = append(drops, job.Query+" "+job.Database+" dropped "+l)
			}
		}
		if res.Outcome != selfmetrics.OutcomeOK {
			failed = append(failed, fmt.Sprintf("event %s %s: %s", job.Query, job.Database, outcomeMessage(res)))
		}
	}

	var b strings.Builder
	for _, l := range formatSamples(samples) {
		b.WriteString(l + "\n")
	}
	b.WriteString("# events\n")
	for _, l := range slices.Concat(formatRecords(records), drops) {
		b.WriteString(l + "\n")
	}
	b.WriteString("# skipped\n")
	for _, s := range plan.Skips {
		b.WriteString(skipLine(s) + "\n")
	}
	for _, s := range eventPlan.Skips {
		b.WriteString("event " + skipLine(s) + "\n")
	}
	b.WriteString("# errors\n")
	for _, f := range failed {
		b.WriteString(strings.ReplaceAll(f, "\n", " ") + "\n")
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write result: %w", err)
	}

	return nil
}

// outcomeMessage is the outcome of a run, with the error when there is one.
func outcomeMessage(r executor.Result) string {
	if r.Err == nil {
		return string(r.Outcome)
	}

	return fmt.Sprintf("%s: %v", r.Outcome, r.Err)
}

func skipLine(s planner.Skip) string {
	if s.Database == "" {
		return fmt.Sprintf("%s: %s", s.Query, s.Reason)
	}

	return fmt.Sprintf("%s %s: %s", s.Query, s.Database, s.Reason)
}

// formatSamples renders samples as `name{k="v"} value` lines sorted by name and labels; a histogram
// becomes its _bucket, _sum and _count lines.
func formatSamples(samples []queries.Sample) []string {
	type rendered struct {
		metric, labels string
		lines          []string
	}
	items := make([]rendered, 0, len(samples))
	for i := range samples {
		s := &samples[i]
		labels := labelPairs(s.Labels)
		r := rendered{metric: s.Metric, labels: strings.Join(labels, ",")}
		if s.Histogram == nil {
			r.lines = []string{series(s.Metric, labels, s.Value)}
		} else {
			h := s.Histogram
			for j, bound := range h.Bounds {
				le := `le="` + strconv.FormatFloat(bound, 'g', -1, 64) + `"`
				r.lines = append(r.lines, series(s.Metric+"_bucket", append(slices.Clone(labels), le), float64(h.Cumulative[j])))
			}
			r.lines = append(r.lines,
				series(s.Metric+"_bucket", append(slices.Clone(labels), `le="+Inf"`), float64(h.Count)),
				series(s.Metric+"_sum", labels, h.Sum),
				series(s.Metric+"_count", labels, float64(h.Count)))
		}
		items = append(items, r)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].metric != items[j].metric {
			return items[i].metric < items[j].metric
		}
		return items[i].labels < items[j].labels
	})

	var out []string
	for _, it := range items {
		out = append(out, it.lines...)
	}

	return out
}

// dropLine renders the non-zero counts of dropped as reason=count, sorted by reason; "" when none.
func dropLine(dropped map[events.DropReason]int) string {
	var parts []string
	for _, reason := range slices.Sorted(maps.Keys(dropped)) {
		if n := dropped[reason]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", reason, n))
		}
	}
	return strings.Join(parts, " ")
}

// formatRecords renders records as `event_name{attribute="value"} timestamp body` lines sorted by event
// name and attributes, in run order within each; the body is its OpenTelemetry JSON form.
func formatRecords(records []events.Record) []string {
	type rendered struct{ name, attributes, line string }
	items := make([]rendered, 0, len(records))
	for i := range records {
		r := &records[i].Record
		var pairs []string
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			pairs = append(pairs, string(kv.Key)+"="+strconv.Quote(kv.Value.String()))
			return true
		})
		attributes := strings.Join(pairs, ",")
		line := fmt.Sprintf("%s{%s} %s %s", r.EventName(), attributes, r.Timestamp().Format(time.RFC3339Nano), r.Body().String())
		items = append(items, rendered{name: r.EventName(), attributes: attributes, line: line})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].name != items[j].name {
			return items[i].name < items[j].name
		}
		return items[i].attributes < items[j].attributes
	})

	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.line)
	}

	return out
}

func labelPairs(labels []queries.Label) []string {
	pairs := make([]string, 0, len(labels))
	for _, l := range labels {
		pairs = append(pairs, l.Key+"="+strconv.Quote(l.Value))
	}

	return pairs
}

func series(name string, labels []string, value float64) string {
	v := strconv.FormatFloat(value, 'g', -1, 64)
	if len(labels) == 0 {
		return name + " " + v
	}

	return name + "{" + strings.Join(labels, ",") + "} " + v
}

func printConfig(ctx context.Context, w io.Writer, open func(context.Context) (engine.Config, error)) error {
	c, err := openConfig(ctx, open)
	if err != nil {
		return err
	}
	out, err := describe(c)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(out)

	clearEnv(ctx)
	pool, facts, connectErr := connect(ctx, c)
	if connectErr == nil {
		pool.Close()
		b.WriteString("# plan\n")
		b.WriteString(livePlan(planner.Build(c.defs, c.settings, facts)))
		if c.settings.Events != nil {
			b.WriteString("# event plan\n")
			b.WriteString(livePlan(planner.BuildEvents(c.eventDefs, c.settings, facts)))
		}
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write configuration: %w", err)
	}

	return connectErr
}

// describe renders the settings and the sources.
func describe(c *config) (string, error) {
	var b strings.Builder
	raw, err := yaml.Marshal(c.settings)
	if err != nil {
		return "", fmt.Errorf("render settings: %w", err)
	}
	b.WriteString("# settings\n")
	b.Write(raw)
	if len(c.attrs) > 0 {
		raw, err := yaml.Marshal(map[string]map[string]string{"resourceAttributes": c.attrs})
		if err != nil {
			return "", fmt.Errorf("render resource attributes: %w", err)
		}
		b.Write(raw)
	}

	b.WriteString("# sources\n")
	for _, st := range c.statuses() {
		if st.Outcome == sources.OutcomeOK {
			fmt.Fprintf(&b, "ok %s\n", st.Source)
			continue
		}
		fmt.Fprintf(&b, "%s %s: %v\n", st.Outcome, st.Source, strings.ReplaceAll(fmt.Sprint(st.Err), "\n", " "))
	}

	return b.String(), nil
}

func livePlan(p planner.Plan) string {
	var b strings.Builder
	for _, j := range p.Jobs {
		fmt.Fprintf(&b, "job %s %s group=%s interval=%s\n", j.Query, j.Database, j.Group, j.Interval)
	}
	for _, s := range p.Skips {
		fmt.Fprintf(&b, "skipped %s\n", skipLine(s))
	}

	return b.String()
}
