package recovery

import (
	"log/slog"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/internal/errheader"
)

// Config defines the recovery middleware configuration.
type Config struct {
	// Skip defines a function to skip this middleware for certain requests.
	Skip func(c *celeris.Context) bool

	// SkipPaths is a list of request paths to exclude from recovery.
	// Matching is exact (no glob or prefix support).
	SkipPaths []string

	// ErrorHandler handles the recovered panic. It receives the panic value
	// as an error: a panic value that is an error is passed as it is (so
	// errors.Is / errors.As see through it); any other value is wrapped as
	// fmt.Errorf("%w: %v", ErrPanic, r), whose text is "recovery: panic: <value>"
	// and which matches ErrPanic with errors.Is. This is the same shape as
	// the ErrorHandler of jwt, keyauth, basicauth and csrf. If it panics
	// itself, the panic is logged and the default response is sent.
	// Default: a JSON 500 response ({"error":"Internal Server Error"}).
	ErrorHandler func(c *celeris.Context, err error) error

	// BrokenPipeHandler handles broken pipe / connection reset panics.
	// When nil, broken pipe panics are logged at WARN level without a stack
	// trace and the middleware returns a descriptive error.
	BrokenPipeHandler func(c *celeris.Context, err any) error

	// StackSize is the max bytes for stack trace capture. Zero and
	// negative values keep the default.
	// Default: 4096.
	StackSize int

	// DisableLogStack turns off the "panic recovered" entry, the one that
	// carries the stack trace. Panics are still caught and the error handler
	// is called. The other entries are still logged: "panic after context
	// cancelled", "panic after response committed", "panic in error handler"
	// and "broken pipe" (turned off by [Config.DisableBrokenPipeLog]).
	// Default: false.
	DisableLogStack bool

	// StackAll captures all goroutine stacks, not just the current one.
	// Default: false (current goroutine only).
	StackAll bool

	// DisableBrokenPipeLog suppresses the WARN-level log for broken pipe
	// and ECONNRESET panics. Default: false (log enabled).
	DisableBrokenPipeLog bool

	// Logger is the slog logger for panic logging. Default: slog.Default().
	Logger *slog.Logger

	// LogLevel is the slog level used for normal panic log entries. It is
	// a [slog.Leveler], read each time an entry is logged (as
	// [slog.HandlerOptions].Level is), so a [*slog.LevelVar] changes the
	// level of a running middleware. A [slog.Level] is a Leveler too,
	// [slog.LevelInfo] included. nil keeps the default.
	// Default: slog.LevelError. Broken pipe panics are always logged
	// at slog.LevelWarn regardless of this setting.
	LogLevel slog.Leveler
}

// defaultStackSize is the default stack trace capture size in bytes.
const defaultStackSize = 4096

// defaultConfig is the default recovery configuration.
var defaultConfig = Config{
	StackSize: defaultStackSize,
	LogLevel:  slog.LevelError,
}

func applyDefaults(cfg Config) Config {
	if cfg.StackSize <= 0 {
		cfg.StackSize = defaultStackSize
	}
	if cfg.LogLevel == nil {
		cfg.LogLevel = defaultConfig.LogLevel
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return cfg
}

var defaultErrorBody = []byte(`{"error":"Internal Server Error"}`)

func defaultErrorHandler(c *celeris.Context, _ any) error {
	errheader.Drop(c)
	return c.Blob(500, "application/json", defaultErrorBody)
}
