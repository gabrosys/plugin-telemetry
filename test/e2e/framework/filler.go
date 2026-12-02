package framework

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// ErrInvalidRefusal is returned for a "refused" line of the filler without a valid time.
var ErrInvalidRefusal = errors.New("invalid refused line")

// fillerScript opens a session every 0.5 s that sleeps until the end; a session PostgreSQL refuses for the
// reserved slots prints "refused <unix time>", any other failure "failed <unix time> <error>".
const fillerScript = `end=$(($(date +%s) + @SECONDS@))
while [ "$(date +%s)" -lt "$end" ]; do
  (out=$(psql -Xqtc "SELECT pg_sleep($((end - $(date +%s))))" 2>&1) || case "$out" in
    *pg_use_reserved_connections*) echo "refused $(date +%s.%N)" ;;
    *) echo "failed $(date +%s.%N) $out" ;;
  esac) &
  sleep 0.5
done
wait`

// FillerPod returns a Pod that, for seconds, keeps opening sessions as the app role of <cluster>-rw, a role
// without pg_use_reserved_connections, so every slot it may use stays taken.
func FillerPod(namespace, name, cluster, image string, seconds int) *corev1.Pod {
	pod := appPod(namespace, name, cluster, image, "filler", strings.ReplaceAll(fillerScript, "@SECONDS@", strconv.Itoa(seconds)))
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "PGCONNECT_TIMEOUT", Value: "5"})

	return pod
}

// Refusals returns the times of the filler's "refused" lines, sorted; concurrent sessions can log them out of order.
func Refusals(logs string) ([]time.Time, error) {
	var out []time.Time
	for line := range strings.Lines(logs) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "refused ")
		if !ok {
			continue
		}
		secs, nanos, _ := strings.Cut(rest, ".")
		s, errS := strconv.ParseInt(secs, 10, 64)
		ns, errN := strconv.ParseInt(nanos, 10, 64)
		if errS != nil || errN != nil {
			return nil, fmt.Errorf("%w: %q", ErrInvalidRefusal, line)
		}
		out = append(out, time.Unix(s, ns))
	}
	slices.SortFunc(out, time.Time.Compare)

	return out, nil
}

// LongestRun returns the first and last time of the longest stretch of times, sorted, whose gaps are at most maxGap.
func LongestRun(times []time.Time, maxGap time.Duration) (from, to time.Time) {
	for i := 0; i < len(times); {
		j := i
		for j+1 < len(times) && times[j+1].Sub(times[j]) <= maxGap {
			j++
		}
		if from.IsZero() || times[j].Sub(times[i]) > to.Sub(from) {
			from, to = times[i], times[j]
		}
		i = j + 1
	}

	return from, to
}
