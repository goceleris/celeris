package compress

import (
	"compress/flate"
	"slices"
	"strings"

	"github.com/goceleris/celeris"
)

// Level controls the compression level for a given encoding.
// The zero value (LevelDefault) selects the library default, which is
// idiomatic Go: a zero-value Config uses sensible defaults for all levels.
type Level int

const (
	// LevelDefault uses the library default compression level.
	// It is intentionally the zero value so that an unset field in Config
	// falls through to the library default.
	LevelDefault Level = 0
	// LevelNone stores data without compression (gzip level 0, brotli level 0).
	LevelNone Level = -1
	// LevelBest is a sentinel that resolves to the encoding-specific maximum:
	// gzip -> 9, brotli -> 11, zstd -> SpeedBestCompression (4).
	LevelBest Level = -2
	// LevelFastest uses the fastest (lowest) compression level.
	LevelFastest Level = 1
)

// Config defines the compress middleware configuration.
type Config struct {
	// Skip defines a function to skip this middleware for certain requests.
	Skip func(c *celeris.Context) bool

	// SkipPaths lists paths to skip from compression (exact match).
	SkipPaths []string

	// MinLength is the minimum response body size (in bytes) required for
	// compression. Responses smaller than this are sent uncompressed.
	// Default: 256. A Config that leaves MinLength at 0 keeps the default,
	// as a call to New with no Config does. To compress every non-empty
	// response whatever its size, set MinLength to 1. A negative value
	// panics.
	MinLength int

	// Encodings lists the supported encodings in server-side priority order.
	// Of the encodings the client accepts with the highest q-value, the first
	// one listed here is used, whatever the order of the client's
	// Accept-Encoding header: "gzip, deflate, br, zstd" (a browser's, with no
	// q-values) gets the first of these four that is listed here. A q-value
	// the client sets still wins: q=0 refuses an encoding, and a higher q
	// beats a lower one whatever the order here.
	// Supported values: "zstd", "br", "gzip", "deflate".
	// Default: ["gzip", "zstd", "br"] (deflate is opt-in only).
	Encodings []string

	// GzipLevel sets the gzip compression level.
	// Default: LevelDefault (0 = library default: klauspost/compress level 5, not the stdlib's 6).
	// Use LevelNone (-1) for store-only (no compression).
	GzipLevel Level

	// BrotliLevel sets the brotli compression level.
	// Default: LevelDefault (0 = library default, brotli level 6).
	// Use LevelNone (-1) for no compression.
	BrotliLevel Level

	// ZstdLevel sets the zstd compression level.
	// Default: LevelDefault (0 = library default).
	// Use LevelNone (-1) for no compression.
	ZstdLevel Level

	// DeflateLevel sets the deflate (raw DEFLATE, RFC 1951) compression level.
	// Deflate is a legacy encoding; prefer gzip, brotli, or zstd for new
	// deployments. Add "deflate" to Encodings to enable it (not included by
	// default). Default: LevelDefault (0 = library default, flate.DefaultCompression).
	DeflateLevel Level

	// ExcludedContentTypes lists content-type prefixes that should not be
	// compressed. Set to an empty slice to disable all content-type exclusions.
	// Default: ["image/", "video/", "audio/"].
	ExcludedContentTypes []string
}

// defaultBrotliLevel is the library-default brotli compression level (6).
const defaultBrotliLevel Level = 6

var defaultConfig = Config{
	MinLength:            256,
	Encodings:            []string{"gzip", "zstd", "br"},
	GzipLevel:            LevelDefault,
	BrotliLevel:          LevelDefault,
	ZstdLevel:            LevelDefault,
	ExcludedContentTypes: []string{"image/", "video/", "audio/"},
}

var supportedEncodings = map[string]struct{}{
	"gzip":    {},
	"br":      {},
	"zstd":    {},
	"deflate": {},
}

func applyDefaults(cfg Config) Config {
	// MinLength: 0 is unset and keeps the default 256. Compressing every
	// non-empty response is MinLength 1.
	if cfg.MinLength == 0 {
		cfg.MinLength = defaultConfig.MinLength
	}
	if len(cfg.Encodings) == 0 {
		cfg.Encodings = defaultConfig.Encodings
	}
	// Levels: LevelDefault (0, the zero value) maps to library defaults in
	// pool initialization. No override needed — the zero value IS the default.
	if cfg.ExcludedContentTypes == nil {
		cfg.ExcludedContentTypes = defaultConfig.ExcludedContentTypes
	}
	return cfg
}

func (cfg Config) validate() {
	if len(cfg.Encodings) == 0 {
		panic("compress: Encodings must not be empty")
	}
	for _, enc := range cfg.Encodings {
		if _, ok := supportedEncodings[enc]; !ok {
			panic("compress: unsupported encoding: " + enc)
		}
	}
	if slices.Contains(cfg.Encodings, "gzip") {
		if cfg.GzipLevel != LevelBest && (cfg.GzipLevel < -1 || cfg.GzipLevel > 9) {
			panic("compress: GzipLevel must be between -1 (LevelNone) and 9")
		}
	}
	if slices.Contains(cfg.Encodings, "br") {
		if cfg.BrotliLevel != LevelBest && (cfg.BrotliLevel < -1 || cfg.BrotliLevel > 11) {
			panic("compress: BrotliLevel must be between -1 (LevelNone) and 11")
		}
	}
	if slices.Contains(cfg.Encodings, "zstd") {
		if cfg.ZstdLevel != LevelBest && (cfg.ZstdLevel < -1 || cfg.ZstdLevel > 4) {
			panic("compress: ZstdLevel must be between -1 (LevelNone) and 4 (SpeedBestCompression), or LevelBest")
		}
	}
	if slices.Contains(cfg.Encodings, "deflate") {
		if cfg.DeflateLevel != LevelBest && (cfg.DeflateLevel < -1 || cfg.DeflateLevel > 9) {
			panic("compress: DeflateLevel must be between -1 (LevelNone) and 9")
		}
	}
	if cfg.MinLength < 0 {
		panic("compress: MinLength must be non-negative")
	}
	for _, ct := range cfg.ExcludedContentTypes {
		if ct == "" {
			panic("compress: ExcludedContentTypes must not contain empty strings")
		}
	}
}

// resolveDeflateLevel maps sentinel levels to compress/flate library values.
func resolveDeflateLevel(l Level) int {
	switch l {
	case LevelDefault:
		return flate.DefaultCompression // -1 in stdlib
	case LevelNone:
		return flate.NoCompression // 0
	case LevelBest:
		return flate.BestCompression // 9
	default:
		return int(l)
	}
}

// isExcluded returns true if the content type matches any excluded prefix.
func isExcluded(contentType string, excluded []string) bool {
	ct := strings.ToLower(contentType)
	for _, prefix := range excluded {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}
