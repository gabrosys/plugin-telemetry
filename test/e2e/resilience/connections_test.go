//go:build e2e

package resilience_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"time"

	apiv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	machineryapi "github.com/cloudnative-pg/machinery/pkg/api"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/gabrosys/plugin-telemetry/internal/podpatch"
	"github.com/gabrosys/plugin-telemetry/test/e2e/framework"
	"github.com/gabrosys/plugin-telemetry/test/e2e/otlp"
	"github.com/gabrosys/plugin-telemetry/test/fixture"
)

const (
	passwordCluster = "slots-password"
	peerCluster     = "slots-peer"
	slotsRole       = "otel_monitor"
	slotsSecret     = "otel-monitor" //nolint:gosec // a Secret name, not a credential
	metricsExporter = "cnpg_metrics_exporter"
	reservedRole    = "pg_use_reserved_connections"
	collectorUp     = "cnpg_collector_up"
	// reservedSlots covers the exporter's default maxConnections (4), one backend left by a broken connection and 3
	// superuser sessions of CNPG's instance manager, which take free slots before superuser_reserved_connections. It
	// opens up to 3 per database and closes them when idle (CNPG v1.30.2 pkg/management/postgres/pool/pool.go:130-131).
	reservedSlots = "8"
	// maxSlots leaves 25 - 3 (superuser_reserved_connections) - 8 = 14 slots for the filler.
	maxSlots = "25"
	// fillSeconds outlasts the wait for the first refusal and the observed window.
	fillSeconds = 300
	// fillGap is the widest gap between two refusals of the filler, which tries every 0.5 s, that still counts as full.
	fillGap      = 3 * time.Second
	fullWindow   = 6 * exportEvery
	fullExports  = 4
	slotsPlan    = 10 * time.Second
	slotsQueries = 5 * time.Second
	exportsWait  = 3 * time.Minute
)

var _ = Describe("connection slots", Ordered, func() {
	var (
		c   client.Client
		cfg *rest.Config
		env framework.Env
		ns  string
	)

	BeforeAll(func(ctx SpecContext) {
		var err error
		env, err = framework.LoadEnv(os.Getenv)
		Expect(err).NotTo(HaveOccurred())
		c, cfg, err = framework.NewClients(env.KubeContext)
		Expect(err).NotTo(HaveOccurred())
		Eventually(framework.PluginAvailable).WithContext(ctx).WithArguments(c).
			WithTimeout(3 * time.Minute).WithPolling(statePoll).Should(BeTrue())
		Expect(framework.CollectorReady(ctx, c)).To(Succeed())

		namespace, err := framework.CreateNamespace(ctx, c, "slots")
		Expect(err).NotTo(HaveOccurred())
		ns = namespace.Name
		DeferCleanup(func(ctx SpecContext) {
			Expect(framework.DeleteNamespace(ctx, c, ns, statePoll)).To(Succeed())
		}, NodeTimeout(4*time.Minute))

		var queries corev1.ConfigMap
		Expect(yaml.UnmarshalStrict(fixture.Read(GinkgoTB(), "testdata", "queries.yaml"), &queries)).To(Succeed())
		queries.Namespace = ns
		Expect(c.Create(ctx, &queries)).To(Succeed())

		// Every export interval holds a facts round and a run of each query.
		exporter := framework.ExporterFor(ns, podpatch.DefaultExporter)
		exporter.Spec.Metrics.PlanInterval = &metav1.Duration{Duration: slotsPlan}
		exporter.Spec.Metrics.DefaultInterval = &metav1.Duration{Duration: slotsQueries}
		Expect(c.Create(ctx, exporter)).To(Succeed())

		Expect(c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: slotsSecret},
			Type:       corev1.SecretTypeBasicAuth,
			StringData: map[string]string{
				corev1.BasicAuthUsernameKey: slotsRole,
				corev1.BasicAuthPasswordKey: rand.Text(),
			},
		})).To(Succeed())
		password := framework.PasswordCluster(ns, passwordCluster, env.PostgresImage, slotsRole, slotsSecret)
		password.Spec.Managed.Roles[0].InRoles = append(password.Spec.Managed.Roles[0].InRoles, reservedRole)
		peer := framework.PeerCluster(ns, peerCluster, env.PostgresImage)
		for _, cluster := range []*apiv1.Cluster{password, peer} {
			cluster.Spec.PostgresConfiguration.Parameters = map[string]string{
				"max_connections":      maxSlots,
				"reserved_connections": reservedSlots,
			}
			cluster.Spec.Monitoring = &apiv1.MonitoringConfiguration{
				CustomQueriesConfigMap: []machineryapi.ConfigMapKeySelector{{
					LocalObjectReference: machineryapi.LocalObjectReference{Name: queriesName},
					Key:                  queriesKey,
				}},
			}
			Expect(c.Create(ctx, cluster)).To(Succeed())
		}
		for _, cluster := range []*apiv1.Cluster{password, peer} {
			key := client.ObjectKeyFromObject(cluster)
			Eventually(func(ctx context.Context) (bool, error) { return framework.ClusterReady(ctx, c, key) }).
				WithContext(ctx).WithTimeout(clusterTimeout).WithPolling(statePoll).Should(BeTrue(), "cluster %s ready", key)
		}
	}, NodeTimeout(12*time.Minute))

	// psql runs statements as postgres in the postgres container of pod and returns the output.
	psql := func(ctx context.Context, pod client.ObjectKey, statements ...string) (string, error) {
		command := []string{"psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1"}
		for _, s := range statements {
			command = append(command, "-c", s)
		}
		out, stderr, err := framework.Exec(ctx, cfg, pod, "postgres", command)
		if err != nil {
			return "", fmt.Errorf("psql in %s: %w: %s", pod, err, stderr)
		}

		return strings.TrimSpace(out), nil
	}

	// healthyExport reports whether the export at t of lines has cnpg_collector_up 1 and the SQL series.
	healthyExport := func(lines []otlp.Line, t time.Time) bool {
		at := otlp.ExportAt(lines, t)
		up := false
		for _, p := range otlp.Points(at, collectorUp) {
			up = up || p.Value == 1
		}

		return up && len(otlp.Points(at, primaryOnlyMetric)) > 0
	}

	DescribeTable("keeps cnpg_collector_up at 1 while non-privileged sessions fill max_connections",
		func(ctx SpecContext, name, role string, grant bool) {
			pod := client.ObjectKey{Namespace: ns, Name: name + "-1"}
			if grant {
				Eventually(psql).WithContext(ctx).WithArguments(pod, "GRANT "+reservedRole+" TO "+role).
					WithTimeout(time.Minute).WithPolling(statePoll).Should(BeEmpty(), "GRANT")
			}
			// The managed role's inRoles apply after the Cluster is ready.
			Eventually(psql).WithContext(ctx).
				WithArguments(pod, fmt.Sprintf("SELECT pg_has_role('%s', '%s', 'USAGE')", role, reservedRole)).
				WithTimeout(2*time.Minute).WithPolling(statePoll).Should(Equal("t"), "%s has the privileges of %s", role, reservedRole)

			reader := framework.NewCollectorReader(cfg)
			podLines := func(ctx context.Context) ([]otlp.Line, error) {
				lines, err := reader.Since(ctx, time.Time{})

				return otlp.ForResource(otlp.ForResource(lines, "service.namespace", ns), "k8s.pod.name", pod.Name), err
			}
			Eventually(func(ctx context.Context) (bool, error) {
				lines, err := podLines(ctx)
				times := otlp.ExportTimes(lines)

				return len(times) > 0 && healthyExport(lines, times[len(times)-1]), err
			}).WithContext(ctx).WithTimeout(exportsWait).WithPolling(statePoll).Should(BeTrue(), "a healthy export before the filler")

			filler := framework.FillerPod(ns, name+"-filler", name, env.PostgresImage, fillSeconds)
			Expect(c.Create(ctx, filler)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(c.Delete(ctx, filler, client.GracePeriodSeconds(0)))).To(Succeed())
			}, NodeTimeout(time.Minute))
			fillerKey := client.ObjectKeyFromObject(filler)
			fillerLogs := func(ctx context.Context) (string, error) {
				return framework.ContainerLogs(ctx, cfg, fillerKey, "", &corev1.PodLogOptions{})
			}

			Eventually(func(ctx context.Context) ([]time.Time, error) {
				logs, err := fillerLogs(ctx)
				if err != nil {
					return nil, err
				}

				return framework.Refusals(logs)
			}).WithContext(ctx).WithTimeout(2*time.Minute).WithPolling(statePoll).ShouldNot(BeEmpty(), "the filler is refused")
			Expect(framework.WaitUntil(ctx, time.Now().Add(fullWindow))).To(Succeed())

			logs, err := fillerLogs(ctx)
			Expect(err).NotTo(HaveOccurred())
			refusals, err := framework.Refusals(logs)
			Expect(err).NotTo(HaveOccurred())
			from, to := framework.LongestRun(refusals, fillGap)
			var failed []string
			for line := range strings.Lines(logs) {
				if strings.HasPrefix(line, "failed ") {
					failed = append(failed, strings.TrimSpace(line))
				}
			}
			AddReportEntry("filler", fmt.Sprintf("%d refusals, full from %s to %s (%s); other failures: %v",
				len(refusals), from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano), to.Sub(from), failed))

			lines, err := podLines(ctx)
			Expect(err).NotTo(HaveOccurred())
			var full, unhealthy []time.Time
			for _, t := range otlp.ExportTimes(lines) {
				if t.Before(from) || t.After(to) {
					continue
				}
				full = append(full, t)
				if !healthyExport(lines, t) {
					unhealthy = append(unhealthy, t)
				}
			}
			AddReportEntry("exports while full", fmt.Sprint(full))
			Expect(len(full)).To(BeNumerically(">=", fullExports), "exports while the filler was refused")
			Expect(unhealthy).To(BeEmpty(), "exports while full without %s 1 or %s", collectorUp, primaryOnlyMetric)
		},
		Entry("password mode, inRoles pg_monitor and pg_use_reserved_connections",
			passwordCluster, slotsRole, false, SpecTimeout(10*time.Minute)),
		Entry("peer mode, GRANT pg_use_reserved_connections TO cnpg_metrics_exporter",
			peerCluster, metricsExporter, true, SpecTimeout(10*time.Minute)),
	)
})
