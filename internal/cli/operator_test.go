package cli_test

import (
	"bytes"
	"errors"
	"io"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/gabrosys/plugin-telemetry/internal/cli"
)

var _ = Describe("operator command", func() {
	It("requires its flags", func() {
		cmd := cli.NewRootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"operator"})
		Expect(cmd.Execute()).To(MatchError(ContainSubstring("server-address")))
	})

	It("fails when the namespace is empty", func() {
		GinkgoT().Setenv("POD_NAMESPACE", "")
		cmd := cli.NewRootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{
			"operator",
			"--server-address=127.0.0.1:0",
			"--server-cert=a", "--server-key=b", "--client-cert=c",
			"--sidecar-image-configmap=cm",
		})
		Expect(cmd.Execute()).To(MatchError(ContainSubstring("namespace")))
	})

	It("rejects an invalid --metrics-endpoint at start", func() {
		GinkgoT().Setenv("POD_NAMESPACE", "ns")
		cmd := cli.NewRootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{
			"operator",
			"--server-address=127.0.0.1:0",
			"--server-cert=a", "--server-key=b", "--client-cert=c",
			"--sidecar-image-configmap=cm",
			"--metrics-endpoint=ftp://collector",
		})
		Expect(cmd.Execute()).To(MatchError(ContainSubstring("exporter.endpoint: must be an http or https URL with a host")))
	})

	It("names $POD_NAMESPACE once in its help and prints no default", func() {
		GinkgoT().Setenv("POD_NAMESPACE", "cnpg-system")
		var out bytes.Buffer
		cmd := cli.NewRootCommand()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"operator", "--help"})
		Expect(cmd.Execute()).To(Succeed())

		var lines []string
		for _, l := range strings.Split(out.String(), "\n") {
			if strings.Contains(l, "--namespace") {
				lines = append(lines, l)
			}
		}
		Expect(lines).To(HaveLen(1))
		Expect(strings.Count(lines[0], "$POD_NAMESPACE")).To(Equal(1))
		Expect(lines[0]).NotTo(ContainSubstring("(default "))
		Expect(lines[0]).NotTo(ContainSubstring("cnpg-system"))
	})

	It("falls back to $POD_NAMESPACE after parsing when --namespace is empty", func() {
		errStop := errors.New("stop")
		var got string
		DeferCleanup(cli.SetOperatorManager(func(namespace, _ string) (manager.Manager, error) {
			got = namespace
			return nil, errStop
		}))
		run := func(extra ...string) error {
			cmd := cli.NewRootCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append([]string{
				"operator",
				"--server-address=127.0.0.1:0",
				"--server-cert=a", "--server-key=b", "--client-cert=c",
				"--sidecar-image-configmap=cm",
			}, extra...))
			GinkgoT().Setenv("POD_NAMESPACE", "ns")
			return cmd.Execute()
		}

		Expect(run()).To(MatchError(errStop))
		Expect(got).To(Equal("ns"))
		Expect(run("--namespace", "other")).To(MatchError(errStop))
		Expect(got).To(Equal("other"))
	})
})
