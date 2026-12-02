//go:build e2e

package plugin_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/gabrosys/plugin-telemetry/api/v1alpha1"
	"github.com/gabrosys/plugin-telemetry/test/e2e/framework"
	"github.com/gabrosys/plugin-telemetry/test/e2e/otlp"
	"github.com/gabrosys/plugin-telemetry/test/fixture"
)

// The EventQuerySet of testdata/eventqueryset.yaml and the collector's logs file (hack/collector.yaml).
const (
	eventQuerySetName = "e2e-events"
	eventName         = "e2e.tick"
	eventInterval     = 5 * time.Second
	// eventStop bounds the time from a set's removal to its last event.
	eventStop = time.Minute
	// eventRuns is how many records a version must reach, so a replica running the query would have sent too.
	eventRuns = 3

	logsNamespace = "telemetry-e2e"
	logsSelector  = "app.kubernetes.io/name"
	logsApp       = "collector"
	logsReader    = "reader"
	logsFile      = "/data/logs.jsonl"
)

// eventRecord is one log record the collector wrote, with the resource attributes that name its sender.
type eventRecord struct {
	Namespace string // service.namespace
	Service   string // service.name
	Pod       string // k8s.pod.name
	Name      string
	Time      time.Time
	Body      map[string]string
}

func eventQuerySet(ns, file string) *v1alpha1.EventQuerySet {
	GinkgoHelper()

	var set v1alpha1.EventQuerySet
	Expect(yaml.UnmarshalStrict(fixture.Read(GinkgoTB(), "testdata", file), &set)).To(Succeed())
	set.Namespace = ns

	return &set
}

var logsUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// decodeEvents decodes every complete line of a logs file.
func decodeEvents(data []byte) ([]eventRecord, error) {
	var out []eventRecord
	lines := bytes.Split(data, []byte("\n"))
	// The last element follows the last newline: empty, or a line still being written.
	for i, raw := range lines[:len(lines)-1] {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		req := &collogspb.ExportLogsServiceRequest{}
		if err := logsUnmarshal.Unmarshal(raw, req); err != nil {
			return nil, fmt.Errorf("decode logs line %d: %w", i+1, err)
		}
		for _, rl := range req.GetResourceLogs() {
			res := otlp.Attributes(rl.GetResource().GetAttributes())
			for _, sl := range rl.GetScopeLogs() {
				for _, lr := range sl.GetLogRecords() {
					body := map[string]string{}
					for _, kv := range lr.GetBody().GetKvlistValue().GetValues() {
						body[kv.GetKey()] = kv.GetValue().GetStringValue()
					}
					out = append(out, eventRecord{
						Namespace: res["service.namespace"], Service: res["service.name"], Pod: res["k8s.pod.name"],
						Name: lr.GetEventName(),
						Time: time.Unix(0, int64(lr.GetTimeUnixNano())), //nolint:gosec // OTLP nanoseconds fit int64
						Body: body,
					})
				}
			}
		}
	}

	return out, nil
}

// collectorEvents returns every record in the logs file of each running collector Pod.
func collectorEvents(ctx context.Context, c client.Client, cfg *rest.Config) ([]eventRecord, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(logsNamespace), client.MatchingLabels{logsSelector: logsApp}); err != nil {
		return nil, fmt.Errorf("list collector pods: %w", err)
	}
	var out []eventRecord
	running := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		running++
		name := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
		stdout, stderr, err := framework.Exec(ctx, cfg, name, logsReader, []string{"cat", logsFile})
		if err != nil {
			return nil, fmt.Errorf("read the logs file of %s: %w: %s", name, err, strings.TrimSpace(stderr))
		}
		recs, err := decodeEvents([]byte(stdout))
		if err != nil {
			return nil, fmt.Errorf("decode the logs file of %s: %w", name, err)
		}
		out = append(out, recs...)
	}
	if running == 0 {
		return nil, fmt.Errorf("%w in %s", framework.ErrNoCollectorPod, logsNamespace)
	}

	return out, nil
}
