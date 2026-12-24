package compress

import (
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/andybalholm/brotli"
	kgzip "github.com/klauspost/compress/gzip"

	"github.com/goceleris/celeris"
)

// CompressedStream wraps a [celeris.StreamWriter] with on-the-fly compression.
// The caller obtains a StreamWriter from [celeris.Context.StreamWriter], then
// wraps it with NewCompressedStream for transparent compression.
//
// Supported encodings: "gzip" and "br" (brotli). Zstd uses EncodeAll (batch)
// and is not suitable for streaming; use the buffered middleware ([New]) for zstd.
//
// Unlike the buffered compress middleware, CompressedStream does not support
// the expansion guard or MinLength threshold — the response is compressed
// unconditionally.
type CompressedStream struct {
	sw       *celeris.StreamWriter
	writer   io.WriteCloser
	encoding string
	closed   bool
	// headed: the head has been sent, by WriteHeader or by the first Write,
	// Flush or Close (celeris#1770).
	headed bool
}

// StreamOption configures streaming compression.
type StreamOption func(*streamConfig)

type streamConfig struct {
	gzipLevel   int
	brotliLevel int
}

// WithGzipLevel sets the gzip compression level for streaming.
// Default: gzip.DefaultCompression (-1).
func WithGzipLevel(level Level) StreamOption {
	return func(c *streamConfig) { c.gzipLevel = resolveGzipLevel(level) }
}

// WithBrotliLevel sets the brotli compression level for streaming.
// Default: 6.
func WithBrotliLevel(level Level) StreamOption {
	return func(c *streamConfig) { c.brotliLevel = resolveBrotliLevel(level) }
}

// NewCompressedStream wraps sw with compression for the given encoding.
// Supported encodings: "gzip", "br". Returns nil if the encoding is
// unsupported or sw is nil.
//
// Optional [StreamOption] values configure compression levels. Without
// options, library defaults are used (gzip level 6, brotli level 6).
//
// Send the head through [CompressedStream.WriteHeader] or let the first Write
// send it. Once sw itself has sent a final status, a CompressedStream can add
// no header, so that head must name the Content-Encoding.
//
// Content-Encoding and Vary headers are set automatically on
// [CompressedStream.WriteHeader]. Any Content-Length in the user headers
// is stripped (streaming responses use chunked transfer encoding).
func NewCompressedStream(sw *celeris.StreamWriter, encoding string, opts ...StreamOption) *CompressedStream {
	if sw == nil {
		return nil
	}

	cfg := streamConfig{
		gzipLevel:   kgzip.DefaultCompression,
		brotliLevel: int(defaultBrotliLevel),
	}
	for _, o := range opts {
		o(&cfg)
	}

	// cs.encoding is set from the constant, not from the caller's string:
	// WriteHeader can run after the handler has returned (a detached stream),
	// and the caller's string can be a request string, a view of the
	// connection's receive buffer on epoll and io_uring (celeris#732).
	cs := &CompressedStream{sw: sw}
	switch encoding {
	case "gzip":
		cs.encoding = "gzip"
		w, err := kgzip.NewWriterLevel(writerFunc(cs.writeRaw), cfg.gzipLevel)
		if err != nil {
			return nil
		}
		cs.writer = w
	case "br":
		cs.encoding = "br"
		w := brotli.NewWriterLevel(writerFunc(cs.writeRaw), cfg.brotliLevel)
		cs.writer = w
	default:
		return nil
	}
	return cs
}

// writerFunc adapts a function to the io.Writer interface. The gzip/brotli
// writers call Write on their destination; this bridges them to StreamWriter.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// writeRaw sends compressed bytes to the underlying StreamWriter.
func (cs *CompressedStream) writeRaw(p []byte) (int, error) {
	return cs.sw.Write(p)
}

// WriteHeader sends the status line and headers with Content-Encoding and
// Vary: Accept-Encoding added automatically (Vary only when headers do not
// name Accept-Encoding already). Any Content-Length header is stripped because
// streaming responses use chunked transfer encoding. An interim (1xx) head
// carries neither of the two, and the final head is still to be sent. Call it
// before the first Write, Flush or Close: without it, that call sends a 200
// head.
func (cs *CompressedStream) WriteHeader(status int, headers [][2]string) error {
	if status >= 100 && status < 200 && status != 101 {
		// Not the response's head (celeris#1770): what the compressed head adds
		// waits for the final one.
		return cs.sw.WriteHeader(status, slices.DeleteFunc(slices.Clone(headers), func(h [2]string) bool {
			return strings.EqualFold(h[0], "content-length")
		}))
	}
	cs.headed = true
	return cs.sw.WriteHeader(status, streamHeaders(cs.encoding, headers))
}

// ensureHead sends the head of a response that began without WriteHeader: the
// status 200 with Content-Encoding and Vary, as WriteHeader(200, nil) sends.
// The StreamWriter under a CompressedStream would send its own implicit head
// at the first compressed byte, with the Context's headers and no
// Content-Encoding, and the bytes would go out under a head that does not name
// the encoding (celeris#1770). Called before the compressor is first written,
// flushed or closed, each of which can put bytes (a gzip header) on the
// StreamWriter. A StreamWriter that is closed or whose request has ended
// refuses the head with ErrStreamEnded: that is not reported here, the Write,
// Flush or Close that follows answers as the StreamWriter does (nil after a
// Close, celeris#1766).
func (cs *CompressedStream) ensureHead() error {
	if cs.headed || cs.sw == nil {
		return nil
	}
	if err := cs.WriteHeader(200, nil); err != nil && !errors.Is(err, celeris.ErrStreamEnded) {
		return err
	}
	return nil
}

// streamHeaders returns the headers WriteHeader sends: Content-Encoding,
// Vary: Accept-Encoding unless the caller's headers name it already (they
// can be the Context's response headers, where AcceptsEncodings put it), and
// the caller's headers without Content-Length.
func streamHeaders(encoding string, headers [][2]string) [][2]string {
	extra := make([][2]string, 0, len(headers)+2)
	extra = append(extra, [2]string{"content-encoding", encoding})
	if !varyNamesAcceptEncoding(headers) {
		extra = append(extra, [2]string{"vary", "Accept-Encoding"})
	}
	for _, h := range headers {
		// Any case: the compressed body is not the length the caller has (a
		// mixed-case name from a caller that does not lowercase survived).
		if len(h[0]) != len("content-length") || !strings.EqualFold(h[0], "content-length") {
			extra = append(extra, h)
		}
	}
	return extra
}

// Write compresses data and sends it to the underlying StreamWriter.
func (cs *CompressedStream) Write(data []byte) (int, error) {
	if !cs.headed {
		if err := cs.ensureHead(); err != nil {
			return 0, err
		}
	}
	return cs.writer.Write(data)
}

// Flush flushes the compressor and the underlying StreamWriter.
func (cs *CompressedStream) Flush() error {
	if err := cs.ensureHead(); err != nil {
		return err
	}
	switch w := cs.writer.(type) {
	case *kgzip.Writer:
		if err := w.Flush(); err != nil {
			return err
		}
	case interface{ Flush() error }:
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return cs.sw.Flush()
}

// Close closes the compressor (writes final bytes/trailer) and the underlying
// StreamWriter. Safe to call multiple times; subsequent calls are no-ops.
func (cs *CompressedStream) Close() error {
	if cs.closed {
		return nil
	}
	cs.closed = true
	if err := cs.ensureHead(); err != nil {
		return err
	}
	err := cs.writer.Close()
	if cs.sw != nil {
		if cerr := cs.sw.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}
