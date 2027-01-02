package logger

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/hostname"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// Logger variables
const (
	TagPid               = "pid"
	TagTime              = "time"
	TagReferer           = "referer"
	TagProtocol          = "protocol"
	TagScheme            = "scheme"
	TagPort              = "port"
	TagIP                = "ip"
	TagIPs               = "ips"
	TagHost              = "host"
	TagMethod            = "method"
	TagPath              = "path"
	TagURL               = "url"
	TagUA                = "ua"
	TagLatency           = "latency"
	TagStatus            = "status"
	TagResBody           = "resBody"
	TagReqHeaders        = "reqHeaders"
	TagQueryStringParams = "queryParams"
	TagBody              = "body"
	TagBytesSent         = "bytesSent"
	TagBytesReceived     = "bytesReceived"
	TagRoute             = "route"
	TagError             = "error"
	TagReqHeader         = "reqHeader:"
	TagRespHeader        = "respHeader:"
	TagLocals            = "locals:"
	TagQuery             = "query:"
	TagForm              = "form:"
	TagCookie            = "cookie:"
	TagBlack             = "black"
	TagRed               = "red"
	TagGreen             = "green"
	TagYellow            = "yellow"
	TagBlue              = "blue"
	TagMagenta           = "magenta"
	TagCyan              = "cyan"
	TagWhite             = "white"
	TagReset             = "reset"
)

// statusUnsent is the non-standard nginx status used in access logs when no response is sent.
const statusUnsent = 444

// ErrTagInvalid is returned by RegisterTag and panicked from MustRegisterTag
// when the supplied tag name or renderer is empty.
var ErrTagInvalid = errors.New("logger: tag name and function are required")

var registeredTags = struct {
	m map[string]LogFunc
	sync.RWMutex
}{
	m: make(map[string]LogFunc),
}

// RegisterTag registers a global logger middleware tag.
// Registered tags are available to logger middleware instances created after
// registration and can be overridden per instance with Config.CustomTags.
// Re-registering a tag replaces the existing tag function.
func RegisterTag(tag string, fn LogFunc) error {
	if tag == "" || fn == nil {
		return ErrTagInvalid
	}

	registeredTags.Lock()
	defer registeredTags.Unlock()

	registeredTags.m[tag] = fn
	return nil
}

// MustRegisterTag registers a global logger middleware tag and panics on failure.
func MustRegisterTag(tag string, fn LogFunc) {
	if err := RegisterTag(tag, fn); err != nil {
		panic(err)
	}
}

// createTagMap function merged the default with the custom tags
func createTagMap(cfg *Config) map[string]LogFunc {
	writeValue := writeSanitizedString
	if isJSONFormat(cfg.Format) {
		writeValue = writeJSONString
	}

	// Set default tags. Those reading the request log nothing for a timed-out request:
	// the timed-out handler may still use it, and even fasthttp's reads write shared state.
	tagFunctions := map[string]LogFunc{
		TagReferer: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return writeSanitizedString(output, c.Get(fiber.HeaderReferer))
		},
		TagProtocol: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return output.Write(data.req.protocol)
			}
			return output.WriteString(c.Protocol())
		},
		TagScheme: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			// Scheme echoes X-Forwarded-Proto / X-Url-Scheme once the proxy is
			// trusted, so it is request-derived like ${ips} and ${ua}.
			if proxyHeadersInUse(c, data) {
				return 0, nil
			}
			return writeSanitizedString(output, c.Scheme())
		},
		TagPort: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.Port())
		},
		TagIP: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			return writeValue(output, clientIP(c, data))
		},
		TagIPs: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			// Ask the framework for the chain rather than read the header a second way:
			// a lower-case "x-forwarded-for:" logged an empty chain while the trust
			// decisions used it. c.IPs() splits and trims, so both wire forms match.
			ips := c.IPs()
			n := 0
			for i, ip := range ips {
				if i > 0 {
					m, err := output.WriteString(",")
					n += m
					if err != nil {
						return n, err
					}
				}
				m, err := writeSanitizedString(output, ip)
				n += m
				if err != nil {
					return n, err
				}
			}
			return n, nil
		},
		TagHost: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if proxyHeadersInUse(c, data) {
				return 0, nil
			}
			if data.answer.TimedOut() {
				host, _ := hostname.SplitPort(utils.TrimSpace(utils.UnsafeString(data.req.host)))
				return writeSanitizedString(output, host)
			}
			return writeSanitizedString(output, c.Hostname())
		},
		TagPath: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			return writeSanitizedString(output, requestPath(c, data))
		},
		TagURL: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return writeValue(output, utils.UnsafeString(data.req.url))
			}
			return writeValue(output, c.OriginalURL())
		},
		TagUA: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return writeSanitizedString(output, c.Get(fiber.HeaderUserAgent))
		},
		TagBody: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			if err := bufferBodyStream(c); err != nil {
				return writeSanitizedString(output, err.Error())
			}
			res := c.Res()
			if res.Written() {
				return writeSanitized(output, c.Body())
			}
			// Body answers an undecodable Content-Encoding itself; the tag only observes.
			status := res.StatusCode()
			body := c.Body()
			if res.Written() {
				res.Status(status)
				res.ResetBody()
			}
			return writeSanitized(output, body)
		},
		TagBytesReceived: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return appendInt(output, c.Req().ContentLength())
		},
		TagBytesSent: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.isRefused() {
				return appendInt(output, 0)
			}
			return appendInt(output, response(c, data).Header.ContentLength())
		},
		TagRoute: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			// A timed-out handler's c.Next may still be setting it.
			if data.answer.TimedOut() {
				return 0, nil
			}
			// Normally the registered pattern, but Ctx.Route falls back to a
			// synthetic route carrying the raw request path when no route
			// matched, so this can be request-derived too.
			return writeSanitizedString(output, c.Route().Path)
		},
		TagResBody: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if settled := data.answer.Settled(); settled != nil {
				return writeSanitized(output, settled.Body())
			}
			if data.isRefused() {
				return 0, nil
			}
			// Res.Body answers nil for a streamed response rather than draining
			// it, so logging cannot buffer an SSE or SendFile body it was only
			// meant to observe.
			return writeSanitized(output, c.Res().Body())
		},
		TagReqHeaders: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			out := make(map[string][]string)
			if err := c.Bind().Header(&out); err != nil {
				return 0, err
			}

			// Sorted by name: the order of a map differs from one log line to the next.
			reqHeaders := make([]string, 0, len(out))
			for k := range out {
				reqHeaders = append(reqHeaders, k)
			}
			slices.Sort(reqHeaders)
			for i, k := range reqHeaders {
				reqHeaders[i] = k + "=" + strings.Join(out[k], ",")
			}
			return writeSanitizedString(output, strings.Join(reqHeaders, "&"))
		},
		TagQueryStringParams: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return writeSanitizedString(output, c.Req().URI().QueryArgs().String())
		},

		TagBlack: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Black)
		},
		TagRed: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Red)
		},
		TagGreen: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Green)
		},
		TagYellow: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Yellow)
		},
		TagBlue: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Blue)
		},
		TagMagenta: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Magenta)
		},
		TagCyan: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Cyan)
		},
		TagWhite: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.White)
		},
		TagReset: func(output Buffer, c fiber.Ctx, _ *Data, _ string) (int, error) {
			return output.WriteString(c.App().Config().ColorScheme.Reset)
		},
		TagError: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			if data.ChainErr != nil {
				if cfg.areColorsEnabled {
					colors := c.App().Config().ColorScheme
					return writeSanitizedColored(output, colors.Red, errorText(data.ChainErr), colors.Reset)
				}
				return writeSanitizedString(output, errorText(data.ChainErr))
			}
			return output.WriteString("-")
		},
		TagReqHeader: func(output Buffer, c fiber.Ctx, data *Data, extraParam string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return writeSanitizedString(output, c.Get(extraParam))
		},
		TagRespHeader: func(output Buffer, c fiber.Ctx, data *Data, extraParam string) (int, error) {
			return writeSanitized(output, fieldname.Peek(&response(c, data).Header, extraParam))
		},
		TagQuery: func(output Buffer, c fiber.Ctx, data *Data, extraParam string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return writeSanitizedString(output, fiber.Query[string](c, extraParam))
		},
		TagForm: func(output Buffer, c fiber.Ctx, data *Data, extraParam string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			if req := c.Request(); req.IsBodyStream() {
				// Only a form body is a FormValue source; past BodyLimit just the query string is left.
				ct := req.Header.ContentType()
				if (mediatype.IsForm(ct) || mediatype.ParsesPostArgs(ct)) && bufferBodyStream(c) != nil {
					return writeSanitizedString(output, c.Query(extraParam))
				}
			}
			return writeSanitizedString(output, c.FormValue(extraParam))
		},
		TagCookie: func(output Buffer, c fiber.Ctx, data *Data, extraParam string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			return writeSanitizedString(output, c.Cookies(extraParam))
		},
		TagLocals: func(output Buffer, c fiber.Ctx, data *Data, extraParam string) (int, error) {
			if data.answer.TimedOut() {
				return 0, nil
			}
			switch v := c.Locals(extraParam).(type) {
			case []byte:
				return writeSanitizedString(output, utils.UnsafeString(v))
			case string:
				return writeSanitizedString(output, v)
			case nil:
				return 0, nil
			default:
				// %v can render arbitrary text (e.g. a struct holding request
				// data), so it goes through the same scrubbing.
				return writeSanitizedValue(output, v)
			}
		},
		TagStatus: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			status := statusCode(c, data)
			if cfg.areColorsEnabled {
				// Written in place rather than with fmt: "%s%3d%s" reflects
				// over three arguments and boxes the status, which measured
				// well over twice the cost of the same three writes.
				colors := c.App().Config().ColorScheme
				return writeColoredInt(output, statusColor(status, &colors), status, 3, colors.Reset)
			}
			return appendInt(output, status)
		},
		TagMethod: func(output Buffer, c fiber.Ctx, data *Data, _ string) (int, error) {
			method := requestMethod(c, data)
			if cfg.areColorsEnabled {
				colors := c.App().Config().ColorScheme
				return writeColored(output, methodColor(method, &colors), method, colors.Reset)
			}
			return output.WriteString(method)
		},
		TagPid: func(output Buffer, _ fiber.Ctx, data *Data, _ string) (int, error) {
			return output.WriteString(data.Pid)
		},
		TagLatency: func(output Buffer, _ fiber.Ctx, data *Data, _ string) (int, error) {
			// Rendered digit-wise rather than with fmt: "%13v" reflects over
			// the Duration, allocates its String, and boxes it, which measured
			// ~5x the cost of appending the same 13 columns in place.
			return appendDurationTag(output, data.Stop.Sub(data.Start), 13)
		},
		TagTime: func(output Buffer, _ fiber.Ctx, data *Data, _ string) (int, error) {
			return output.WriteString(data.Timestamp)
		},
	}
	registeredTags.RLock()
	maps.Copy(tagFunctions, registeredTags.m)
	registeredTags.RUnlock()

	// merge with custom tags from user
	maps.Copy(tagFunctions, cfg.CustomTags)

	return tagFunctions
}

// response returns the response the client receives: the timed-out handler may still write c's own, and one that goes on after
// c.End changes it for nobody.
func response(c fiber.Ctx, data *Data) *fasthttp.Response {
	if settled := data.answer.Settled(); settled != nil {
		return settled
	}
	return c.Response()
}

// isRefused reports whether the server refused the request. The ErrorHandler answers it after the logger, and not with
// the body the middleware wrote, unless that was sent already.
func (d *Data) isRefused() bool { return d.refusal != nil && d.answer.Settled() == nil }

// statusCode returns the response status for logging, or 444 for a request without any response, as after Drop. A hijack
// keeps its status, unless net/http's server has the connection: its handler usually writes the answer itself, as a
// WebSocket upgrade does.
func statusCode(c fiber.Ctx, data *Data) int {
	status := response(c, data).StatusCode()
	if data.answer.Settled() != nil {
		return status
	}
	// Not asked of data.answer, which is empty in a Data that a LoggerFunc made itself.
	if answer.Of(false, c.RequestCtx()).Nothing(status) {
		return statusUnsent
	}
	if data.refusal != nil {
		return data.refusal.Code // the middleware may have set another one
	}
	return status
}

// requestMethod is c.Method, or what it was before the handler of a timed-out request could override it.
func requestMethod(c fiber.Ctx, data *Data) string {
	if data.answer.TimedOut() {
		return data.req.method
	}
	return c.Method()
}

// requestPath is c.Path, or what it was before the handler of a timed-out request could override it.
func requestPath(c fiber.Ctx, data *Data) string {
	if data.answer.TimedOut() {
		return utils.UnsafeString(data.req.path)
	}
	return c.Path()
}

// proxyHeadersInUse reports whether IP, Host and Scheme would read the headers of a request
// timeout.New gave up on, which its handler may still be reading.
func proxyHeadersInUse(c fiber.Ctx, data *Data) bool {
	return data.answer.TimedOut() && c.IsProxyTrusted()
}

// clientIP is c.IP, or empty where that would read headers the timed-out handler may still read.
func clientIP(c fiber.Ctx, data *Data) string {
	if proxyHeadersInUse(c, data) {
		return ""
	}
	return c.IP()
}
