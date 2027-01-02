package logger

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/logtemplate"
	"github.com/gofiber/fiber/v3/internal/underway"
)

func loadTimestamp(value *atomic.Value) string {
	if timestamp, ok := value.Load().(string); ok {
		return timestamp
	}

	return ""
}

// defaultErrPadding is the initial column width used by the default access-log
// formatter to align the request path against the optional error suffix. The
// width grows on first request to fit the longest registered route, but a
// non-zero default keeps short-lived test apps (with no routes) readable.
const defaultErrPadding = 15

// What a logger notes that it waits for. Once the routing is restarted, a request reaches the logger again.
const (
	waitsForHandlers     uint8 = iota + 1 // the handlers behind it
	waitsForErrorHandler                  // the ErrorHandler
)

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Get timezone location
	tz, err := time.LoadLocation(cfg.TimeZone)
	if err != nil {
		cfg.timeZoneLocation = time.Local
	} else {
		cfg.timeZoneLocation = tz
	}

	// Check if format contains latency
	cfg.isLatencyEnabled = strings.Contains(cfg.Format, "${"+TagLatency+"}")

	timeEnabled := strings.Contains(cfg.Format, "${"+TagTime+"}")
	var timestamp *atomic.Value
	if timeEnabled {
		if cfg.TimeDone != nil {
			// Caller-managed lifecycle: dedicated updater so it can be stopped
			// via TimeDone (useful for tests and short-lived apps).
			timestamp = &atomic.Value{}
			timestamp.Store(time.Now().In(cfg.timeZoneLocation).Format(cfg.TimeFormat))
			startTimestampUpdater(timestamp, &cfg)
		} else {
			// Process-lifetime shared updater, deduplicated by format/zone/interval.
			timestamp = sharedTimestamp(cfg.TimeFormat, cfg.timeZoneLocation, cfg.TimeInterval)
		}
	}
	// Set PID once
	pid := strconv.Itoa(os.Getpid())

	// Set variables
	var (
		once     sync.Once
		dataPool = sync.Pool{New: func() any { return new(Data) }}
	)

	// Err padding starts at the documented default and grows once on first
	// request to fit the longest registered route path.
	errPadding := defaultErrPadding
	errPaddingStr := strconv.Itoa(errPadding)

	// Before handling func
	cfg.BeforeHandlerFunc(&cfg)
	if isJSONFormat(cfg.Format) {
		cfg.areColorsEnabled = false // an escape sequence is not valid JSON
	}

	logsTag := func(tag string) bool { return strings.Contains(cfg.Format, "${"+tag+"}") }
	logsMethod, logsPath, logsURL := logsTag(TagMethod), logsTag(TagPath), logsTag(TagURL)
	logsProtocol, logsHost := logsTag(TagProtocol), logsTag(TagHost)

	// Logger data
	// instead of analyzing the template inside(handler) each time, this is done once before
	// and we create several slices of the same length with the functions to be executed and fixed parts.
	template, err := logtemplate.Build[fiber.Ctx, Data](cfg.Format, createTagMap(&cfg))
	if err != nil {
		if translated := translateBuildError(err); translated != nil {
			panic(translated)
		}
		panic(err)
	}
	templateChain, logFuncChain := template.Chains()

	// Return new handler
	return func(c fiber.Ctx) error {
		// A handler restarted the routing, and gets the error of the handlers that run now. The logger that waits for
		// it logs the request.
		before := underway.Of(c).Get(&cfg)
		if before == waitsForHandlers {
			return c.Next()
		}

		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// The ErrorHandler did, for a page that can fail as well, and may have another one for that.
		if before == waitsForErrorHandler {
			if after, err := runHandlers(c, &cfg, before, nil); after.TimedOut() {
				return err
			}
			return nil
		}

		// Set error padding once
		once.Do(func() {
			// get longest possible path
			stack := c.App().Stack()
			for m := range stack {
				for r := range stack[m] {
					if len(stack[m][r].Path) > errPadding {
						errPadding = len(stack[m][r].Path)
						errPaddingStr = strconv.Itoa(errPadding)
					}
				}
			}
		})

		// Logger data
		data := dataPool.Get().(*Data) //nolint:forcetypeassert,errcheck // We store nothing else in the pool
		// no need for a reset, as long as we always override everything
		data.Pid = pid
		data.ErrPaddingStr = errPaddingStr
		if timeEnabled {
			data.Timestamp = loadTimestamp(timestamp)
		} else {
			data.Timestamp = ""
		}
		// These compiled chains are shared across requests, so a custom
		// LoggerFunc must only read them — never append to or reorder them.
		// Walk Data.TemplateChain and Data.LogFuncChain in step; the helper the
		// default logger uses for this lives in internal/ and is not importable
		// from outside the module.
		data.TemplateChain = templateChain
		data.LogFuncChain = logFuncChain
		// put data back in the pool
		defer dataPool.Put(data)

		// Copied while nothing else uses the request: the handler of one that times out may still rewrite it.
		if logsMethod {
			data.req.method = c.Method()
		}
		if logsPath {
			data.req.path = append(data.req.path[:0], c.Path()...)
		}
		if logsURL || logsProtocol || logsHost {
			req := &c.RequestCtx().Request
			if logsURL {
				data.req.url = append(data.req.url[:0], req.Header.RequestURI()...)
			}
			if logsProtocol {
				data.req.protocol = append(data.req.protocol[:0], req.Header.Protocol()...)
			}
			if logsHost {
				// The host c.Hostname parses once proxy headers are out: a timed-out line logs no other.
				data.req.host = append(data.req.host[:0], req.URI().Host()...)
			}
		}

		// Set latency start time
		if cfg.isLatencyEnabled {
			data.Start = time.Now()
		}

		// Handle request, store err for logging
		data.refusal, _ = errors.AsType[*fiber.Error](c.Refusal())
		data.answer, data.ChainErr = runHandlers(c, &cfg, before, data.refusal)

		// Set latency stop time
		if cfg.isLatencyEnabled {
			data.Stop = time.Now()
		}

		// Logger instance & update some logger data fields
		err := cfg.LoggerFunc(c, data, &cfg)
		if err == nil && data.answer.TimedOut() {
			// The error handler answered nothing, and the error keeps the middleware before us off the handler's response.
			return data.ChainErr
		}
		return err
	}
}

// runHandlers runs the handlers behind the logger, has the ErrorHandler answer their error and returns that error.
func runHandlers(c fiber.Ctx, cfg *Config, before uint8, refusal *fiber.Error) (answer.Answer, error) {
	notes := underway.Of(c)
	notes.Set(cfg, waitsForHandlers)
	defer func() {
		// A handler that a timeout gave up on may still restart the routing. The ErrorHandler for a refused request runs
		// after the logger, and when it restarts the routing, the request is logged already.
		if refusal == nil && !answer.Of(c.IsAbandoned(), c.RequestCtx()).TimedOut() {
			notes.Set(cfg, before)
		}
	}()

	chainErr := c.Next()
	after := answer.Of(c.IsAbandoned(), c.RequestCtx())
	if chainErr == nil || refusal != nil || after.TimedOut() {
		return after, chainErr
	}

	// The error handler of the app serving this request: one logger may be registered in several apps.
	notes.Set(cfg, waitsForErrorHandler)
	err := c.App().ErrorHandler(c, chainErr)
	if after = answer.Of(c.IsAbandoned(), c.RequestCtx()); after.TimedOut() {
		// A handler it restarted to did, and may still write the response. The error is that of the timeout, also when
		// the error handler returns another one or none.
		status := after.Response().StatusCode()
		if timeoutErr, ok := errors.AsType[*fiber.Error](err); ok && timeoutErr != nil && timeoutErr.Code == status {
			return after, err
		}
		return after, fiber.NewError(status)
	}
	if err != nil {
		// The error handler failed, so fall back to a bare 500. SendStatus only
		// sets the status and body on the response and does no I/O; if it fails,
		// there is no further fallback left.
		_ = c.SendStatus(fiber.StatusInternalServerError) //nolint:errcheck // no further fallback if this fails
	}
	return after, chainErr
}

// startTimestampUpdater refreshes the cached formatted timestamp until TimeDone
// is closed.
func startTimestampUpdater(timestamp *atomic.Value, cfg *Config) {
	_ = startTimestampUpdaterWithStop(timestamp, cfg)
}

func startTimestampUpdaterWithStop(timestamp *atomic.Value, cfg *Config) <-chan struct{} {
	stopped := make(chan struct{})
	if !strings.Contains(cfg.Format, "${"+TagTime+"}") {
		close(stopped)
		return stopped
	}

	go func() {
		defer close(stopped)
		ticker := time.NewTicker(cfg.TimeInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				timestamp.Store(time.Now().In(cfg.timeZoneLocation).Format(cfg.TimeFormat))
			case <-cfg.TimeDone:
				return
			}
		}
	}()
	return stopped
}
