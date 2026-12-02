package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// EventQuerySet holds queries whose rows are sent as OpenTelemetry events. A TelemetryExporter lists
// the sets it uses in spec.events.querySets.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=eqs
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EventQuerySet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec holds the queries.
	Spec EventQuerySetSpec `json:"spec"`
}

// EventQuerySetList is a list of EventQuerySet.
//
// +kubebuilder:object:root=true
type EventQuerySetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EventQuerySet `json:"items"`
}

// EventQuerySetSpec holds the queries of an EventQuerySet.
type EventQuerySetSpec struct {
	// Queries maps a query key to its definition. A key starts with a letter or underscore and
	// continues with letters, digits and underscores, up to 63 characters.
	//
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=128
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-zA-Z_][a-zA-Z0-9_]{0,62}$'))",message="query names must match ^[a-zA-Z_][a-zA-Z0-9_]{0,62}$"
	Queries map[string]EventQuery `json:"queries"`
}

// EventQuery is a query that reads the rows of a time window and sends each row as an event.
type EventQuery struct {
	// Query is the SQL to run, with $1 as the window's lower bound and $2 as its upper bound, both timestamptz.
	//
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`

	// TimestampColumn is the timestamptz result column that holds each row's event time.
	//
	// +kubebuilder:validation:MinLength=1
	TimestampColumn string `json:"timestampColumn"`

	// Interval is how often the query runs, such as 30s. At least 1s.
	//
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^[-+]?(0|(([0-9]+([.][0-9]*)?|[.][0-9]+)([nuµμm]?s|m|h))+)$')",message="interval must be a Go duration, such as 30s, 1m30s or 500ms"
	// +kubebuilder:validation:XValidation:rule="!self.matches('^[-+]?(0|(([0-9]+([.][0-9]*)?|[.][0-9]+)([nuµμm]?s|m|h))+)$') || duration(self) >= duration('1s')",message="interval must be at least 1s"
	Interval metav1.Duration `json:"interval"`

	// Tolerance is how far back each run re-reads before the previous run's upper bound. From 0s to 1h.
	//
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^[-+]?(0|(([0-9]+([.][0-9]*)?|[.][0-9]+)([nuµμm]?s|m|h))+)$')",message="tolerance must be a Go duration, such as 5s, 1m30s or 500ms"
	// +kubebuilder:validation:XValidation:rule="!self.matches('^[-+]?(0|(([0-9]+([.][0-9]*)?|[.][0-9]+)([nuµμm]?s|m|h))+)$') || duration(self) >= duration('0s')",message="tolerance must be at least 0s"
	// +kubebuilder:validation:XValidation:rule="!self.matches('^[-+]?(0|(([0-9]+([.][0-9]*)?|[.][0-9]+)([nuµμm]?s|m|h))+)$') || duration(self) <= duration('1h')",message="tolerance must be at most 1h"
	Tolerance metav1.Duration `json:"tolerance"`

	// Instances is primary, to run the query on the primary only, or all. The default is primary.
	//
	// +kubebuilder:validation:Enum=primary;all
	// +optional
	Instances string `json:"instances,omitempty"`

	// PredicateQuery is SQL that runs first. Query runs only when the first column of the first row is true.
	//
	// +optional
	PredicateQuery string `json:"predicate_query,omitempty"`

	// RunOnServer is a semantic version range of PostgreSQL servers the query runs on, such as ">=18.0.0".
	//
	// +optional
	RunOnServer string `json:"runonserver,omitempty"`

	// TargetDatabases lists the databases to run the query in, as for a MetricQuerySet query.
	//
	// +kubebuilder:validation:MaxItems=64
	// +optional
	TargetDatabases []string `json:"target_databases,omitempty"`

	// Name replaces the query key as the event name.
	//
	// +optional
	Name string `json:"name,omitempty"`
}
