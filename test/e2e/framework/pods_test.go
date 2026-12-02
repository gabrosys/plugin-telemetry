package framework_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/gabrosys/plugin-telemetry/internal/metadata"
	"github.com/gabrosys/plugin-telemetry/internal/preflight"
	"github.com/gabrosys/plugin-telemetry/test/e2e/framework"
)

var _ = Describe("DecodeReport", func() {
	It("decodes the report line", func() {
		rep, err := framework.DecodeReport(`{"uid":65534,"podTokenPresent":false,` +
			`"kube":{"username":"system:serviceaccount:ns:c.telemetry","clusterReadable":true},` +
			`"postgres":{"host":"/controller/run","user":"cnpg_metrics_exporter","connected":true,` +
			`"currentUser":"cnpg_metrics_exporter","walFiles":2,"archiveStatusFiles":1}}` + "\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(rep).To(Equal(preflight.Report{
			UID:  65534,
			Kube: &preflight.KubeReport{Username: "system:serviceaccount:ns:c.telemetry", ClusterReadable: true},
			Postgres: &preflight.PostgresReport{
				Host:               "/controller/run",
				User:               "cnpg_metrics_exporter",
				Connected:          true,
				CurrentUser:        "cnpg_metrics_exporter",
				WALFiles:           2,
				ArchiveStatusFiles: 1,
			},
		}))
	})

	DescribeTable("rejects",
		func(out string) {
			_, err := framework.DecodeReport(out)
			Expect(err).To(MatchError(framework.ErrInvalidReport))
		},
		Entry("empty output", ""),
		Entry("text", "Error: boom\n"),
		Entry("an unknown key", `{"uid":1,"surprise":true}`),
		Entry("a second document", "{\"uid\":1}\n{\"uid\":2}\n"),
	)
})

var _ = Describe("DecodeReportFromLogs", func() {
	const (
		line   = `{"level":"info","msg":"starting preflight"}`
		report = `{"uid":65534,"podTokenPresent":false}`
	)

	It("returns the report among log lines", func() {
		rep, err := framework.DecodeReportFromLogs(line + "\n" + report + "\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(rep).To(Equal(preflight.Report{UID: 65534}))
	})

	DescribeTable("rejects",
		func(logs string) {
			_, err := framework.DecodeReportFromLogs(logs)
			Expect(err).To(MatchError(framework.ErrInvalidReport))
		},
		Entry("no report", line+"\nError: boom\n"),
		Entry("empty logs", ""),
		Entry("two reports", report+"\n"+line+"\n"+report+"\n"),
	)
})

var _ = Describe("SidecarRestarts", func() {
	It("reads the sidecar's count from the init container statuses and is 0 without one", func() {
		pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "other", RestartCount: 9}, {Name: metadata.SidecarContainerName, RestartCount: 2},
		}}}
		Expect(framework.SidecarRestarts(pod)).To(Equal(int32(2)))
		Expect(framework.SidecarRestarts(&corev1.Pod{})).To(Equal(int32(0)))
	})
})

var _ = Describe("RunPod", func() {
	It("fails when the image cannot be pulled", func(ctx SpecContext) {
		c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				pod, ok := obj.(*corev1.Pod)
				Expect(ok).To(BeTrue())
				pod.Status = corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{Name: "run", State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"},
					}}},
				}

				return nil
			},
		}).Build()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "run"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "run", Image: "example.invalid/missing"}}},
		}

		runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := framework.RunPod(runCtx, c, &rest.Config{}, pod)
		Expect(err).To(MatchError(framework.ErrImagePull))
		Expect(err).To(MatchError(ContainSubstring("ImagePullBackOff")))
		Expect(runCtx.Err()).NotTo(HaveOccurred(), "RunPod waited for a terminal phase")
	}, SpecTimeout(10*time.Second))
})
