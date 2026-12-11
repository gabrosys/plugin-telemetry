//go:build e2e

package resilience_test

import (
	"context"
	"fmt"
	"time"

	apiv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gabrosys/plugin-telemetry/test/e2e/framework"
)

const (
	failoverTimeout = 3 * time.Minute
	failoverPoll    = 250 * time.Millisecond
	failoverSlack   = 30 * time.Second
	pluginContainer = "plugin-telemetry"
)

// newestPluginPod returns the plugin Pod that logged the newest hook call for the suite's namespace after since.
func (s *suite) newestPluginPod(ctx context.Context, since time.Time) (string, error) {
	plugins, err := framework.PluginPods(ctx, s.c)
	if err != nil {
		return "", fmt.Errorf("list plugin pods: %w", err)
	}

	var (
		newest time.Time
		pod    string
	)
	for _, plugin := range plugins {
		calls, err := framework.HookCalls(ctx, s.cfg, plugin, since)
		if err != nil {
			return "", fmt.Errorf("hook calls of %s: %w", plugin, err)
		}
		for _, call := range calls {
			if call.Namespace == s.ns && call.Time.After(newest) {
				newest, pod = call.Time, plugin
			}
		}
	}

	return pod, nil
}

// fault breaks a plugin replica and may return a check that runs right after the primary's delete.
type fault func(ctx context.Context, plugin *corev1.Pod) (afterDelete func(ctx context.Context))

// failover applies fault to the plugin replica with the newest hook call, deletes the primary and returns
// the old primary, the new one and the time from the delete's return until the new one is a ready endpoint of -rw.
func (s *suite) failover(ctx context.Context, apply fault) (oldPrimary, newPrimary string, took time.Duration) {
	GinkgoHelper()

	s.healthy(ctx)

	start := time.Now()
	stop := s.traffic(ctx)
	defer stop()

	var hit string
	Eventually(func(ctx context.Context) (string, error) {
		var err error
		hit, err = s.newestPluginPod(ctx, start)

		return hit, err
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(statePoll).ShouldNot(BeEmpty(), "no hook call for %s", s.ns)

	var afterDelete func(ctx context.Context)
	if apply != nil {
		var plugin corev1.Pod
		Expect(s.c.Get(ctx, client.ObjectKey{Namespace: pluginNamespace, Name: hit}, &plugin)).To(Succeed())
		afterDelete = apply(ctx, &plugin)
	}

	var cluster apiv1.Cluster
	Expect(s.c.Get(ctx, s.cluster, &cluster)).To(Succeed())
	oldPrimary = cluster.Status.CurrentPrimary
	primary := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns, Name: oldPrimary}}
	Expect(s.c.Delete(ctx, &primary, client.GracePeriodSeconds(1))).To(Succeed())
	deleted := time.Now()
	if afterDelete != nil {
		afterDelete(ctx)
	}

	Eventually(func(ctx context.Context) (string, error) {
		ready, err := framework.ReadyEndpoints(ctx, s.c, s.ns, clusterName+"-rw")
		if err != nil {
			return "", err
		}
		for _, name := range ready {
			if name != oldPrimary {
				newPrimary = name
			}
		}

		return newPrimary, nil
	}).WithContext(ctx).WithTimeout(failoverTimeout).WithPolling(failoverPoll).ShouldNot(BeEmpty(), "no new primary in -rw")
	took = time.Since(deleted)

	stop()
	AddReportEntry("failover", fmt.Sprintf("plugin replica hit: %s, old: %s, new: %s, took: %s", hit, oldPrimary, newPrimary, took))
	calls, err := framework.FailedHookCalls(ctx, s.cfg, s.ns, start)
	Expect(err).NotTo(HaveOccurred())
	AddReportEntry("failover failed hook calls", fmt.Sprint(calls))

	return oldPrimary, newPrimary, took
}

// failoverSpecs adds the specs that measure a failover with both plugin replicas up, then with one replica deleted or
// hard-killed.
func failoverSpecs(s *suite) {
	var baseline time.Duration

	check := func(apply fault) func(ctx SpecContext) {
		return func(ctx SpecContext) {
			Expect(baseline).NotTo(BeZero(), "the baseline failover did not run")
			old, newer, took := s.failover(ctx, apply)
			Expect(newer).NotTo(Equal(old))
			Expect(took).To(BeNumerically("<=", baseline+failoverSlack))
		}
	}

	It("measures a failover with both plugin replicas up", func(ctx SpecContext) {
		old, newer, took := s.failover(ctx, nil)
		Expect(newer).NotTo(Equal(old))
		baseline = took
	}, SpecTimeout(6*time.Minute))

	It("a failover with one plugin replica deleted takes at most 30 s more",
		check(func(ctx context.Context, plugin *corev1.Pod) func(context.Context) {
			Expect(s.c.Delete(ctx, plugin)).To(Succeed())

			return nil
		}), SpecTimeout(6*time.Minute))

	// The first kill restarts the container at once; the second, of the restarted container, puts it in kubelet's
	// crash back-off (10 s at least), so the primary's delete lands while the container is down and not ready.
	It("a failover with one plugin replica hard-killed takes at most 30 s more",
		check(func(ctx context.Context, plugin *corev1.Pod) func(context.Context) {
			key := client.ObjectKeyFromObject(plugin)
			status := func(ctx context.Context) (corev1.ContainerStatus, error) {
				var p corev1.Pod
				if err := s.c.Get(ctx, key, &p); err != nil {
					return corev1.ContainerStatus{}, err
				}
				*plugin = p

				return containerStatus(&p, pluginContainer), nil
			}

			first := containerStatus(plugin, pluginContainer)
			Expect(framework.KillContainer(ctx, plugin, pluginContainer)).To(Succeed())
			Eventually(status).WithContext(ctx).WithTimeout(time.Minute).WithPolling(failoverPoll).Should(And(
				HaveField("RestartCount", first.RestartCount+1),
				HaveField("State.Running", Not(BeNil())),
				HaveField("ContainerID", Not(Equal(first.ContainerID))),
			), "the killed container runs again")

			Expect(framework.KillContainer(ctx, plugin, pluginContainer)).To(Succeed())
			down := And(HaveField("Ready", BeFalse()), HaveField("State.Running", BeNil()))
			Eventually(status).WithContext(ctx).WithTimeout(time.Minute).WithPolling(failoverPoll).Should(down,
				"the container killed again is down")

			return func(ctx context.Context) {
				st, err := status(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(st).To(down, "the killed container was ready when the primary was deleted")
			}
		}), SpecTimeout(6*time.Minute))
}

func containerStatus(pod *corev1.Pod, container string) corev1.ContainerStatus {
	for _, st := range pod.Status.ContainerStatuses {
		if st.Name == container {
			return st
		}
	}

	return corev1.ContainerStatus{}
}
