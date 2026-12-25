// Package otel provides OpenTelemetry tracing and metrics middleware
// for celeris.
//
// [New] returns a [celeris.HandlerFunc] that creates a server span per
// request, propagates context via configured propagators, and records
// request duration and active request count as OTel metrics. By default
// it reads the global TracerProvider, MeterProvider, and TextMapPropagator;
// supply a [Config] to use explicit providers.
//
// Downstream handlers retrieve the active span with [SpanFromContext].
// Span names default to "METHOD /route/pattern"; override with
// [Config].SpanNameFormatter. Attributes follow OTel semconv v1.32.0.
//
// Metrics recorded: http.server.request.duration (s),
// http.server.active_requests, http.server.request.body.size (By),
// http.server.response.body.size (By). Set [Config].DisableMetrics for
// tracing-only mode.
//
// The route attribute (http.route, and the route label of the metrics) is the
// route pattern, or one of the sentinels [celeris.Context.FullPath] reports
// for a request no route matched: "<unmatched>", "<method-not-allowed>", and
// "<options>" for the automatic answer to an OPTIONS request. It is omitted
// when FullPath is empty.
//
// PII controls: client.address is opt-in ([Config].CollectClientIP);
// user_agent.original is opt-out ([Config].CollectUserAgent).
// Cardinality: the metric attribute sets hold the method (unknown methods
// as _OTHER), the route pattern, the scheme (http or https; any other
// value, which only a [celeris.Context.SetScheme] override can give, as
// _OTHER), the status and, when
// [Config].ServerPort is set, server.port. server.address, which comes
// from the client's Host header, is on spans only unless
// [Config].MetricServerAddress opts in.
// Use [Config].Skip, [Config].SkipPaths, or [Config].Filter to exclude
// endpoints from tracing.
//
// When a custom error handler sends another status than the error names, the
// status recorded here is the error's.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/observability
package otel
