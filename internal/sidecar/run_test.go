package sidecar_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gabrosys/pgotlp/engine"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/sidecar"
)

var _ = Describe("the resource of a run", func() {
	It("reads the newest resource attributes at every call", func() {
		attrs := map[string]string{"team": "a"}
		res := sidecar.ResourceFunc("c", "ns", func() map[string]string { return attrs }, func(string) string { return "" }, "i")

		team := func() string {
			v, _ := res().Set().Value("team")
			return v.AsString()
		}
		Expect(team()).To(Equal("a"))
		attrs = map[string]string{"team": "b"}
		Expect(team()).To(Equal("b"))
	})

	It("has no extra attributes without an attributes source", func() {
		res := sidecar.ResourceFunc("c", "ns", nil, func(string) string { return "" }, "i")
		_, ok := res().Set().Value("team")
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("Run", func() {
	It("passes ReservedPrefix to the engine, which disables a query whose metric names start with it", func() {
		dir := GinkgoT().TempDir()
		write := func(name, content string) string {
			GinkgoHelper()
			path := filepath.Join(dir, name)
			Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
			return path
		}
		write("q.yaml", "otel_x:\n  query: SELECT 1\n  metrics:\n    - v: {usage: GAUGE}\n")
		config := write("settings.yaml", "metricPrefix: cnpg_\npostgres: {host: 127.0.0.1, port: 1, user: monitor}\n"+
			"sources: [q.yaml]\nexporter: {endpoint: http://127.0.0.1:1/v1/metrics}\n")
		var mu sync.Mutex // guards logs
		var logs strings.Builder
		sink := funcr.New(func(prefix, args string) {
			mu.Lock()
			defer mu.Unlock()
			logs.WriteString(prefix + args + "\n")
		}, funcr.Options{})
		ctx, cancel := context.WithCancel(logr.NewContext(context.Background(), sink))
		done := make(chan error, 1)
		go func() {
			done <- sidecar.Run(ctx, sidecar.Options{Config: engine.FileConfig(config), Getenv: func(string) string { return "" }})
		}()
		DeferCleanup(func() {
			cancel()
			Eventually(done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		})

		Eventually(func() string {
			mu.Lock()
			defer mu.Unlock()
			return logs.String()
		}).WithTimeout(10 * time.Second).Should(MatchRegexp(`"query disabled".*"query"="otel_x".*"reason"="metric names start with cnpg_otel_"`))
	})
})
