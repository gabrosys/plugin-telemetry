// Package events defines event queries and holds the window state of their runs.
package events

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/gabrosys/plugin-telemetry/internal/queries"
	"github.com/gabrosys/plugin-telemetry/internal/sources"
)

// Definition is an event query ready to plan. The embedded Definition carries the fields a metric query
// plans and runs with; its Fingerprint covers what changes the window instead.
type Definition struct {
	queries.Definition
	EventName       string
	TimestampColumn string
	Interval        time.Duration
	Tolerance       time.Duration
}

// Define turns an event query into its Definition, the planning fields defined as for a metric query.
func Define(key string, q sources.EventQuery, opts queries.Options) Definition {
	d := Definition{
		Definition: queries.Define(key, queries.UserQuery{
			Query: q.Query, PredicateQuery: q.PredicateQuery, Primary: q.Instances != "all",
			RunOnServer: q.RunOnServer, TargetDatabases: q.TargetDatabases,
		}, opts),
		EventName:       key,
		TimestampColumn: q.TimestampColumn,
		Interval:        q.Interval,
		Tolerance:       q.Tolerance,
	}
	if q.Name != "" {
		d.EventName = q.Name
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %d %d", q.Query, q.TimestampColumn, q.Interval, q.Tolerance))
	d.Fingerprint = hex.EncodeToString(sum[:])
	return d
}
