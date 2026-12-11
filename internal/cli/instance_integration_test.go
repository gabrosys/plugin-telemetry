//go:build integration

package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/pgotlp/export"
	"github.com/gabrosys/pgotlp/test/pgtest"
)

var _ = Describe("instance test and print-config against PostgreSQL", Ordered, func() {
	var (
		config string
		server *pgtest.Postgres
	)

	BeforeAll(func(ctx SpecContext) {
		image := os.Getenv("POSTGRES_IMAGE")
		Expect(image).NotTo(BeEmpty(), "POSTGRES_IMAGE must name the PostgreSQL image (make test-integration sets it)")
		export.ClearEnv()

		var err error
		server, err = pgtest.Start(ctx, image)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { Expect(server.Terminate(ctx)).To(Succeed()) })

		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "extra.yaml"), []byte(`extra_probe:
  query: SELECT 42 AS value
  metrics:
    - value:
        usage: GAUGE
        description: A probe.
`), 0o600)).To(Succeed())
		Expect(server.Exec(ctx, `CREATE TABLE cli_events (ts timestamptz, msg text);
GRANT SELECT ON cli_events TO `+pgtest.MonitorUser+`;
INSERT INTO cli_events VALUES (now() - interval '10 seconds', 'in'), (now() - interval '1 hour', 'old'), (now() + interval '1 hour', 'future')`)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "events.yaml"), []byte(`recent:
  query: SELECT ts, msg FROM cli_events WHERE ts >= $1 AND ts < $2 ORDER BY ts
  timestampColumn: ts
  interval: 1m
  tolerance: 5s
  name: cli.recent
old_server:
  query: SELECT now() AS ts
  timestampColumn: ts
  interval: 1m
  tolerance: 0s
  runonserver: "<10.0.0"
outside:
  query: SELECT ts, msg FROM cli_events WHERE msg <> 'in' AND $1::timestamptz < $2
  timestampColumn: ts
  interval: 1m
  tolerance: 5s
no_database:
  query: SELECT now() AS ts
  timestampColumn: ts
  interval: 1m
  tolerance: 0s
  target_databases: ["no_such_*"]
`), 0o600)).To(Succeed())
		config = filepath.Join(dir, "engine.yaml")
		Expect(os.WriteFile(config, fmt.Appendf(nil, `metricPrefix: cnpg_
postgres:
  host: %s
  port: %d
  user: %s
  passwordFile: %s
sources:
  - extra.yaml
exporter:
  endpoint: http://127.0.0.1:4318/v1/metrics
events:
  sources:
    - events.yaml
  endpoint: http://127.0.0.1:4318/v1/logs
`, server.Host, server.Port, pgtest.MonitorUser, server.MonitorConfig(dir).PasswordFile), 0o600)).To(Succeed())
	}, NodeTimeout(5*time.Minute))

	It("runs every planned job once and prints the series", func(ctx SpecContext) {
		out, err := execute(ctx, "instance", "test", "--config", config)
		Expect(err).NotTo(HaveOccurred())

		var series []string
		for _, l := range strings.Split(out, "\n") {
			if l == "" || strings.HasPrefix(l, "#") {
				break
			}
			series = append(series, l)
		}
		Expect(series).To(ContainElement("cnpg_extra_probe_value 42"))
		Expect(series).To(ContainElement(HavePrefix(`cnpg_collector_lo_pages{datname="postgres"} `)))
		Expect(out).To(ContainSubstring("# skipped"))
		Expect(out).To(ContainSubstring("# errors"))
	}, NodeTimeout(time.Minute))

	It("runs each event query once as a first run and prints its records", func(ctx SpecContext) {
		// A first run reads back one interval plus tolerance from the server's time; the row stays inside it.
		Expect(server.Exec(ctx, "UPDATE cli_events SET ts = now() - interval '10 seconds' WHERE msg = 'in'")).To(Succeed())
		out, err := execute(ctx, "instance", "test", "--config", config)
		Expect(err).NotTo(HaveOccurred())

		_, rest, found := strings.Cut(out, "# events\n")
		Expect(found).To(BeTrue(), out)
		records, _, _ := strings.Cut(rest, "#")
		Expect(strings.Split(strings.TrimSuffix(records, "\n"), "\n")).To(ConsistOf(
			"outside postgres dropped outside_window=2",
			MatchRegexp(`^cli\.recent\{db\.namespace="postgres"\} \d{4}-\d\d-\d\dT[0-9:.]+Z \{"msg":"in","ts":"[^"]+Z"\}$`)))
		Expect(out).NotTo(ContainSubstring("recent postgres dropped"))
		Expect(out).To(ContainSubstring("event old_server: runonserver\n"))
		Expect(out).To(ContainSubstring("event no_database: no matching database\n"))
		_, errs, _ := strings.Cut(out, "# errors\n")
		Expect(errs).To(BeEmpty())
	}, NodeTimeout(time.Minute))

	It("lists the event queries with their planned databases and skip reasons", func(ctx SpecContext) {
		out, err := execute(ctx, "instance", "print-config", "--config", config)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("ok " + filepath.Join(filepath.Dir(config), "events.yaml") + "\n"))
		_, plan, found := strings.Cut(out, "# event plan\n")
		Expect(found).To(BeTrue(), out)
		Expect(plan).To(Equal("job outside postgres group= interval=1m0s\n" +
			"job recent postgres group= interval=1m0s\n" +
			"skipped no_database: no matching database\n" +
			"skipped old_server: runonserver\n"))
	}, NodeTimeout(time.Minute))

	It("prints no event plan without events", func(ctx SpecContext) {
		raw, err := os.ReadFile(config) //nolint:gosec // the spec wrote this path
		Expect(err).NotTo(HaveOccurred())
		head, _, found := strings.Cut(string(raw), "events:\n")
		Expect(found).To(BeTrue())
		noEvents := filepath.Join(filepath.Dir(config), "no-events.yaml")
		Expect(os.WriteFile(noEvents, []byte(head), 0o600)).To(Succeed())

		out, err := execute(ctx, "instance", "print-config", "--config", noEvents)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("# plan\n"))
		Expect(out).NotTo(ContainSubstring("# event plan"))
	}, NodeTimeout(time.Minute))

	It("prints the plan from live facts", func(ctx SpecContext) {
		out, err := execute(ctx, "instance", "print-config", "--config", config)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("job extra_probe postgres group= interval=30s"))
		Expect(out).NotTo(ContainSubstring("unplanned"))
	}, NodeTimeout(time.Minute))

	It("fails test and print-config with the superuser error when the session role is a superuser", func(ctx SpecContext) {
		const role = "cnpg_super_test"
		DeferCleanup(func(ctx SpecContext) { Expect(server.Exec(ctx, "DROP ROLE IF EXISTS "+role)).To(Succeed()) })
		Expect(server.Exec(ctx, "CREATE ROLE "+role+" LOGIN SUPERUSER PASSWORD '"+pgtest.MonitorPassword+"'")).To(Succeed())

		raw, err := os.ReadFile(config) //nolint:gosec // the spec wrote this path
		Expect(err).NotTo(HaveOccurred())
		superuser := filepath.Join(filepath.Dir(config), "superuser.yaml")
		Expect(os.WriteFile(superuser, []byte(strings.Replace(string(raw), "user: "+pgtest.MonitorUser, "user: "+role, 1)), 0o600)).To(Succeed())

		for _, sub := range []string{"test", "print-config"} {
			_, err := execute(ctx, "instance", sub, "--config", superuser)
			Expect(err).To(MatchError(ContainSubstring("the session role is a superuser")), sub)
		}
	}, NodeTimeout(time.Minute))
})
