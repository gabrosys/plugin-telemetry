package framework_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/gabrosys/plugin-telemetry/test/e2e/framework"
)

var _ = Describe("FillerPod", func() {
	It("runs the filler script for the given seconds against <cluster>-rw with the app credentials", func() {
		pod := framework.FillerPod("ns", "filler", "c1", "img", 90)

		Expect(pod.Namespace).To(Equal("ns"))
		Expect(pod.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(pod.Spec.Containers).To(HaveLen(1))
		ctr := pod.Spec.Containers[0]
		Expect(ctr.Image).To(Equal("img"))
		Expect(ctr.Command).To(HaveLen(3))
		Expect(ctr.Command[2]).To(ContainSubstring("+ 90"))
		Expect(ctr.Command[2]).To(ContainSubstring("pg_use_reserved_connections"))
		env := map[string]corev1.EnvVar{}
		for _, e := range ctr.Env {
			env[e.Name] = e
		}
		Expect(env["PGHOST"].Value).To(Equal("c1-rw"))
		for name, key := range map[string]string{"PGUSER": "username", "PGPASSWORD": "password", "PGDATABASE": "dbname"} {
			Expect(env[name].ValueFrom.SecretKeyRef.Name).To(Equal("c1-app"), name)
			Expect(env[name].ValueFrom.SecretKeyRef.Key).To(Equal(key), name)
		}
	})
})

var _ = Describe("Refusals", func() {
	It("returns the time of each refused line, sorted, and skips the rest", func() {
		logs := strings.Join([]string{
			"refused 1764590002.000000007",
			"refused 1764590000.250000000",
			"failed 1764590001.000000000 psql: error: connection to server failed",
			"FATAL:  remaining connection slots",
			"",
		}, "\n")

		times, err := framework.Refusals(logs)
		Expect(err).NotTo(HaveOccurred())
		Expect(times).To(Equal([]time.Time{time.Unix(1764590000, 250000000), time.Unix(1764590002, 7)}))
	})

	It("fails on a refused line without a valid time", func() {
		_, err := framework.Refusals("refused soon\n")
		Expect(err).To(MatchError(framework.ErrInvalidRefusal))
	})
})

var _ = Describe("LongestRun", func() {
	at := func(s float64) time.Time { return time.Unix(0, 0).Add(time.Duration(s * float64(time.Second))) }

	It("returns the longest stretch whose gaps are at most maxGap", func() {
		from, to := framework.LongestRun([]time.Time{at(0), at(1), at(5), at(5.5), at(6), at(7.5), at(20)}, 2*time.Second)
		Expect(from).To(Equal(at(5)))
		Expect(to).To(Equal(at(7.5)))
	})

	It("returns zero times for no refusal", func() {
		from, to := framework.LongestRun(nil, time.Second)
		Expect(from.IsZero()).To(BeTrue())
		Expect(to.IsZero()).To(BeTrue())
	})
})
