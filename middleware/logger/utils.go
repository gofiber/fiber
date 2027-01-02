package logger

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/bufpool"
	"github.com/gofiber/fiber/v3/internal/logtemplate"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	fiberlog "github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
)

// errorText is err.Error(), except that fmt renders a typed nil such as a nil *fiber.Error, whose Error would panic.
func errorText(err error) string {
	if nilerror.IsNil(err) {
		return fmt.Sprint(err) //nolint:perfsprint // fmt survives the panic of a nil receiver, err.Error() does not
	}
	return err.Error()
}

func methodColor(method string, colors *fiber.Colors) string {
	if colors == nil {
		return ""
	}
	switch method {
	case fiber.MethodGet, fiber.MethodQuery:
		return colors.Cyan
	case fiber.MethodPost:
		return colors.Green
	case fiber.MethodPut:
		return colors.Yellow
	case fiber.MethodDelete:
		return colors.Red
	case fiber.MethodPatch:
		return colors.White
	case fiber.MethodHead:
		return colors.Magenta
	case fiber.MethodOptions:
		return colors.Blue
	default:
		return colors.Reset
	}
}

func statusColor(code int, colors *fiber.Colors) string {
	if colors == nil {
		return ""
	}
	switch {
	case code >= fiber.StatusOK && code < fiber.StatusMultipleChoices:
		return colors.Green
	case code >= fiber.StatusMultipleChoices && code < fiber.StatusBadRequest:
		return colors.Blue
	case code >= fiber.StatusBadRequest && code < fiber.StatusInternalServerError:
		return colors.Yellow
	default:
		return colors.Red
	}
}

type customLoggerWriter[T any] struct {
	loggerInstance fiberlog.AllLogger[T]
	level          fiberlog.Level
}

// Write implements io.Writer and forwards the payload to the configured logger.
func (cl *customLoggerWriter[T]) Write(p []byte) (int, error) {
	// A copy: p is a pooled buffer the next request writes over, and a logger may keep the message.
	msg := string(p)
	switch cl.level {
	case fiberlog.LevelTrace:
		cl.loggerInstance.Trace(msg)
	case fiberlog.LevelDebug:
		cl.loggerInstance.Debug(msg)
	case fiberlog.LevelInfo:
		cl.loggerInstance.Info(msg)
	case fiberlog.LevelWarn:
		cl.loggerInstance.Warn(msg)
	case fiberlog.LevelError:
		cl.loggerInstance.Error(msg)
	default:
		return 0, nil
	}

	return len(p), nil
}

// LoggerToWriter is a helper function that returns an io.Writer that writes to a custom logger.
// You can integrate 3rd party loggers such as zerolog, logrus, etc. to logger middleware using this function.
//
// Valid levels: fiberlog.LevelInfo, fiberlog.LevelTrace, fiberlog.LevelWarn, fiberlog.LevelDebug, fiberlog.LevelError
func LoggerToWriter[T any](logger fiberlog.AllLogger[T], level fiberlog.Level) io.Writer {
	// Check if customLogger is nil
	if logger == nil {
		fiberlog.Panic("LoggerToWriter: customLogger must not be nil")
	}

	// Check if level is valid
	if level == fiberlog.LevelFatal || level == fiberlog.LevelPanic {
		fiberlog.Panic("LoggerToWriter: invalid level")
	}

	return &customLoggerWriter[T]{
		level:          level,
		loggerInstance: logger,
	}
}

// writeSanitized writes p to output with ASCII control bytes replaced by
// spaces (tabs are preserved), so user-controlled values such as a request
// body or a decoded query parameter cannot inject CR/LF and forge log lines.
func writeSanitized(output Buffer, p []byte) (int, error) {
	return logtemplate.WriteSanitized(output, p)
}

// errBodyInUse is logged in place of a body that is left to the response.
var errBodyInUse = errors.New("request body not read: the streamed response may come from it")

// bufferBodyStream bounds a streamed body before Body or FormValue would answer one past
// BodyLimit 413 and so replace the response the handler already chose. It leaves one alone that
// nobody has read if the response is a stream, which can be made of it.
func bufferBodyStream(c fiber.Ctx) error {
	req := c.Request()
	if !req.IsBodyStream() {
		return nil
	}
	if c.Response().IsBodyStream() {
		return errBodyInUse
	}
	return bodystream.Buffer(req, c.App().Server().MaxRequestBodySize)
}

// writeSanitizedString is writeSanitized for strings. It also escapes `"` and `\`, so a value cannot end a
// quoted field of the format, as in CombinedFormat or JSONFormat.
func writeSanitizedString(output Buffer, s string) (int, error) {
	idx := utils.IndexNonQuotable(s)
	if idx == -1 {
		return output.WriteString(s)
	}
	return writeEscaped(output, s, idx)
}

// writeEscaped is the slow path of writeSanitizedString from idx, the first byte to replace; split out so the
// clean path carries no defer.
func writeEscaped(output Buffer, s string, idx int) (int, error) {
	b := bufpool.Logs.Get()
	defer bufpool.Logs.Put(b)
	b.B = append(b.B, s[:idx]...)
	for i := idx; i < len(s); i++ {
		switch ch := s[i]; {
		case ch == '"' || ch == '\\':
			b.B = append(b.B, '\\', ch)
		case logtemplate.IsControlByte(ch):
			b.B = append(b.B, ' ')
		default:
			b.B = append(b.B, ch)
		}
	}
	return output.Write(b.B)
}

// isJSONFormat reports whether format is one of the predefined formats that write JSON.
func isJSONFormat(format string) bool {
	return format == JSONFormat || format == ECSFormat
}

// writeJSONString is writeSanitizedString for the predefined JSON formats: RFC 8259 also wants a tab escaped
// (section 7) and the text in UTF-8 (section 8.1).
func writeJSONString(output Buffer, s string) (int, error) {
	s = strings.ToValidUTF8(s, "\uFFFD")
	written := 0
	for {
		value, rest, hasTab := strings.Cut(s, "\t")
		n, err := writeSanitizedString(output, value)
		written += n
		if err != nil || !hasTab {
			return written, err
		}
		n, err = output.WriteString(`\t`)
		written += n
		if err != nil {
			return written, err
		}
		s = rest
	}
}

// writeColored writes value between the two color escapes. Both the sequences
// and value are written verbatim: it backs the tags whose uncolored branch
// also writes value unscrubbed, so wrapping it in color must not change what
// reaches the log.
func writeColored(output Buffer, color, value, reset string) (int, error) {
	n, err := output.WriteString(color)
	if err != nil {
		return n, err
	}
	m, err := output.WriteString(value)
	n += m
	if err != nil {
		return n, err
	}
	m, err = output.WriteString(reset)
	return n + m, err
}

// writeColoredInt is writeColored for a decimal right-aligned to width.
func writeColoredInt(output Buffer, color string, v, width int, reset string) (int, error) {
	n, err := output.WriteString(color)
	if err != nil {
		return n, err
	}
	m, err := appendIntTag(output, v, width)
	n += m
	if err != nil {
		return n, err
	}
	m, err = output.WriteString(reset)
	return n + m, err
}

// writeSanitizedColored writes value between the two color escapes, scrubbing
// only value. The color sequences are library-controlled and must reach the
// output verbatim.
func writeSanitizedColored(output Buffer, color, value, reset string) (int, error) {
	n, err := output.WriteString(color)
	if err != nil {
		return n, err
	}
	m, err := writeSanitizedString(output, value)
	n += m
	if err != nil {
		return n, err
	}
	m, err = output.WriteString(reset)
	return n + m, err
}

// SanitizeValue returns s with ASCII control bytes replaced by spaces,
// preserving horizontal tab. It is the control-byte scrubbing the built-in tags
// apply to request-derived values, exported so that code taking one of the paths
// that bypasses those tags can apply it too:
//
//   - a tag registered with RegisterTag, MustRegisterTag or RegisterContextTag
//   - an entry in Config.CustomTags
//   - a Config.LoggerFunc, which replaces the whole rendering pipeline
//
// Any of those can write a value that reached the handler percent-decoded — a
// query parameter, a form field, a header — and an unscrubbed CR/LF there
// forges an extra access-log line.
//
// Clean input, the overwhelmingly common case, is returned unchanged with no
// allocation. Only ASCII controls are replaced; bytes at or above 0x80 pass
// through, so a value that may carry C1 controls (U+0080–U+009F, including
// NEL U+0085) needs its own handling.
func SanitizeValue(s string) string {
	return sanitizeLogValue(s)
}

// sanitizeLogValue returns s with ASCII control bytes replaced by spaces
// (tabs preserved). It is the string-returning counterpart of
// writeSanitizedString, for the default-format writer, which composes its line
// with fmt.Fprintf and fixed-width padding rather than by writing tags into
// the buffer. Clean input — the overwhelmingly common case — is returned
// unchanged with no allocation.
func sanitizeLogValue(s string) string {
	idx := logtemplate.IndexControlByte(s)
	if idx == -1 {
		return s
	}
	return string(logtemplate.ScrubControls(s, idx))
}

// writeSanitizedValue renders v with %v and writes the scrubbed result.
//
// The rendering goes through a pooled scratch buffer because the bytes have to
// be scrubbed before they reach output, and scrubbing in place afterwards is
// not an option: Buffer is an interface, and an implementation whose Bytes()
// returns a copy would silently skip the scrub. The pool keeps that
// indirection allocation-free; it costs roughly 30ns over writing straight to
// output, paid only by ${locals:} values that are neither string nor []byte.
func writeSanitizedValue(output Buffer, v any) (int, error) {
	b := bufpool.Logs.Get()
	defer bufpool.Logs.Put(b)

	// Called without assignment deliberately: the only error Fprintf can report
	// is one from the writer, and bufpool.Buffer.Write always returns
	// a nil error. The error that matters — a failed write to output — is the
	// one returned below.
	fmt.Fprintf(b, "%v", v)
	return writeSanitizedString(output, utils.UnsafeString(b.B))
}
