package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/sse"
)

// ErrUnknownEvent is returned by [SSESender.Send] for data whose type no event of the route is registered for.
var ErrUnknownEvent = errors.New("openapi: no event of the route has the type of the data")

// SSESender writes the events of a [TypedSSE] route, naming each by the type of its data.
type SSESender struct {
	stream *sse.Stream
	names  map[reflect.Type]string
}

// Send writes data as the event its type is registered under. Strings and byte slices are written as they are,
// other values as JSON. It returns ErrUnknownEvent for data of another type, and the stream's error once the
// stream has ended, such as when the client went away.
func (s *SSESender) Send(data any) error {
	return s.SendWithID("", data)
}

// SendWithID is Send with the event's id, which a reconnecting client sends back in Last-Event-ID.
func (s *SSESender) SendWithID(id string, data any) error {
	if data == nil {
		return fmt.Errorf("%w: <nil>", ErrUnknownEvent)
	}
	name, ok := s.names[derefType(reflect.TypeOf(data))]
	if !ok {
		return fmt.Errorf("%w: %T", ErrUnknownEvent, data)
	}
	// The stream writes a string, a byte slice and raw JSON as they are, and any other value as JSON: a pointer to
	// one of them is sent as the value, as its event's schema describes it.
	switch value := data.(type) {
	case *string:
		if value != nil {
			data = *value
		}
	case *[]byte:
		if value != nil {
			data = *value
		}
	case *json.RawMessage:
		if value != nil {
			data = *value
		}
	}
	if err := s.stream.Event(sse.Event{Name: name, ID: id, Data: data}); err != nil {
		return fmt.Errorf("openapi: send event %q: %w", name, err)
	}
	return nil
}

// Stream returns the underlying stream, for comments, the retry delay, Last-Event-ID and the stream's context.
func (s *SSESender) Stream() *sse.Stream {
	return s.stream
}

// WithSSEConfig configures the stream of a [TypedSSE] route: its retry delay, heartbeat, write timeout, OnClose
// and the other fields of sse.Config, whose Handler TypedSSE sets.
func WithSSEConfig(cfg sse.Config) TypedOption {
	return func(c *typedConfig) { c.sse = &cfg }
}

// sseRequestKey is the key of the request a TypedSSE route read, in the Locals of the stream's request.
type sseRequestKey struct{}

// TypedSSE registers a GET route that streams Server-Sent Events, and documents its request from Req, as [Typed]
// does, and its events from events, which maps each event name to a value of the type of its data:
//
//	openapi.TypedSSE(app, "/orders/:id/events", map[string]any{
//	    "status":  OrderStatus{},
//	    "shipped": Shipment{},
//	}, func(c fiber.Ctx, req *OrderRef, send *openapi.SSESender) error {
//	    return send.Send(OrderStatus{State: "packed"}) // an event named status
//	})
//
// The request is read before the stream starts, so a request that does not bind or validate is answered with 400
// as on a typed route; then handler writes the events through send, which names each by the type of its data.
// The stream is the one of the sse middleware: [WithSSEConfig] sets its retry delay, heartbeat and the rest.
//
// The response's status and headers are sent when the stream opens, before handler runs, so an error handler returns
// cannot become an HTTP error: WithSSEConfig's OnClose receives it. WithErrors and WithErrorsFrom document the
// answers given before the stream opens, by the request's reading or by middleware.
//
// The response is documented as text/event-stream whose items are one of the events: an object with the event's
// name, its data's schema, an id and a retry delay (itemSchema in OpenAPI 3.2, an array before). TypedSSE takes
// WithMiddleware, WithStrict, WithRequestTransform, WithErrors and WithErrorsFrom; it panics on the options that
// shape a response or a body, on an empty or invalid event name, on no events, and on two events of one type.
func TypedSSE[Req any](router fiber.Router, path string, events map[string]any, handler func(c fiber.Ctx, req *Req, send *SSESender) error, options ...TypedOption) *RouteDoc {
	cfg := typedConfig{}
	for _, option := range options {
		option(&cfg)
	}
	if len(cfg.statuses) > 0 || len(cfg.produces) > 0 || cfg.responseTransform != nil || cfg.strict {
		panic("openapi: TypedSSE takes no WithStatus, WithProduces, WithResponseTransform or WithStrictBody, which shape a response or a body")
	}
	names, schema := sseEvents(events)
	addErrors := docAddErrors(cfg.errors) // checked now: a route the call panics for is not left registered
	request := newTypedRequest[Req](fiber.MethodGet, path, &cfg)

	streamConfig := sse.Config{}
	if cfg.sse != nil {
		streamConfig = *cfg.sse
	}
	streamConfig.Handler = func(c fiber.Ctx, stream *sse.Stream) error {
		req, ok := c.Locals(sseRequestKey{}).(*Req)
		if !ok {
			return errors.New("openapi: the stream's request is missing")
		}
		return handler(c, req, &SSESender{stream: stream, names: names})
	}
	stream := sse.New(streamConfig)
	wrapped := func(c fiber.Ctx) error {
		req, err := request.read(c)
		if err != nil {
			return err
		}
		c.Locals(sseRequestKey{}, req)
		return stream(c)
	}

	handlers := append(slices.Clone(cfg.middleware), wrapped)
	doc := Doc(router.Add([]string{fiber.MethodGet}, path, handlers[0], handlers[1:]...))
	documentTypedRequest(doc, fiber.MethodGet, reflect.TypeFor[Req](), nil)
	doc.ResponseContent(fiber.StatusOK, "A stream of events", map[string]RouteMediaType{
		fiber.MIMETextEventStream: {ItemSchema: schema},
	})
	handlerName := funcName(handler)
	doc.apply(func(op *Operation) {
		op.handlerName, op.strictQuery = handlerName, request.strictQuery != nil
		op.validatesSchema = request.schema != nil
	})
	doc.apply(addErrors)
	return doc
}

// sseEvents returns the event name of each data type, and the schema of an event of the stream. It panics on no
// events, an empty name or one with a line break, a nil value, and two events of one type.
func sseEvents(events map[string]any) (map[reflect.Type]string, modelSchema) {
	if len(events) == 0 {
		panic("openapi: TypedSSE needs at least one event")
	}
	names := make(map[reflect.Type]string, len(events))
	ordered := make([]string, 0, len(events))
	for name, model := range events {
		// The stream trims the spaces around a name, so a name must be what is sent.
		if name == "" || strings.ContainsAny(name, "\r\n") || strings.Trim(name, " ") != name {
			panic(fmt.Sprintf("openapi: TypedSSE event name %q must be non-empty, without line breaks or surrounding spaces", name))
		}
		if model == nil {
			panic("openapi: TypedSSE event " + name + " needs a value of the type of its data")
		}
		t := derefType(reflect.TypeOf(model))
		if other, taken := names[t]; taken {
			first, second := min(name, other), max(name, other)
			panic("openapi: TypedSSE events " + first + " and " + second + " have the same data type " + t.String() + ", so a sent value cannot name its event")
		}
		names[t] = name
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	byName := make(map[string]reflect.Type, len(names))
	for t, name := range names {
		byName[name] = t
	}
	// The stream writes a byte slice as its text and raw JSON as itself, not as JSON base64 or a string.
	dataSchema := func(t reflect.Type) any {
		switch t {
		case reflect.TypeFor[[]byte]():
			return map[string]any{schemaKeyType: schemaTypeString}
		case reflect.TypeFor[json.RawMessage]():
			return map[string]any{}
		default:
			return typeModel{t: t}
		}
	}
	variant := func(name string) map[string]any {
		return map[string]any{
			"title":       name,
			schemaKeyType: schemaTypeObject,
			schemaKeyProperties: map[string]any{
				"event": map[string]any{schemaKeyType: schemaTypeString, schemaKeyEnum: []any{name}},
				"data":  dataSchema(byName[name]),
				"id":    map[string]any{schemaKeyType: schemaTypeString},
				"retry": map[string]any{schemaKeyType: schemaTypeInteger, schemaKeyMinimum: 0, keyDescription: "The reconnection delay, in milliseconds."},
			},
			schemaKeyRequired: []any{"event", "data"},
		}
	}
	if len(ordered) == 1 {
		return names, variant(ordered[0])
	}
	variants := make([]any, len(ordered))
	for i, name := range ordered {
		variants[i] = variant(name)
	}
	return names, modelSchema{schemaKeyOneOf: variants}
}
