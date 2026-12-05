// Package recovery provides panic recovery middleware for celeris.
//
// The middleware catches panics from downstream handlers, logs the stack trace
// via slog, and returns a configurable error response instead of crashing the
// server. Register it as early as possible in the middleware chain so it wraps
// all other handlers.
//
// Basic usage with defaults (4 KB stack trace, JSON 500 response):
//
//	server.Use(recovery.New())
//
// [New] accepts an optional [Config] to customise behaviour; a field left at
// its zero value keeps its default. Key fields:
//   - [Config].ErrorHandler: error handler (receives the panic as an error).
//   - [Config].BrokenPipeHandler: custom handler for broken pipe / ECONNRESET panics.
//   - [Config].StackSize: max bytes for stack trace capture (default 4096; zero or negative keeps the default).
//   - [Config].DisableLogStack: turn off the "panic recovered" entry (the one with the stack); other panic entries are still logged.
//   - [Config].LogLevel: a [slog.Leveler] for normal panic entries, read at each log call, so a [slog.LevelVar] works (nil keeps the default [slog.LevelError]; [slog.LevelInfo] is a value).
//   - [Config].Logger: slog logger (default [slog.Default]).
//   - [Config].Skip / [Config].SkipPaths: skip recovery for selected requests.
//
// Panics with [http.ErrAbortHandler] are re-panicked to preserve standard
// library abort semantics. Broken pipe and ECONNRESET panics are logged at
// WARN level without a stack trace.
//
// The package exports sentinel errors for use with [errors.Is]:
//   - [ErrPanic]: a recovered panic whose value is not an error (an error panic
//     value is passed to [Config].ErrorHandler as it is).
//   - [ErrBrokenPipe]: broken pipe or ECONNRESET.
//   - [ErrPanicContextCancelled]: panic after request context was cancelled.
//   - [ErrPanicResponseCommitted]: panic after response has been committed.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/error-handling
package recovery
