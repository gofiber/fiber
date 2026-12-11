package openapi

// Tests for typed_sse.go: a typed stream of Server-Sent Events and its documentation.

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/sse"

	"github.com/stretchr/testify/require"
)

type orderStatus struct {
	State string `json:"state"`
}

type orderShipment struct {
	Carrier string `json:"carrier"`
}

type orderRef struct {
	Since string `query:"since"`
	ID    int    `uri:"id"`
}

// sseApp registers GET /orders/:id/events, which sends a status, a shipment by pointer and a plain string, and
// stores in sendErr what sending an unregistered type returned.
func sseApp(t *testing.T, sendErr *error) *fiber.App { //nolint:gocritic // ptrToRefParam: the stream writes the error back
	t.Helper()
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: nil}, ErrorHandler: ProblemErrorHandler})
	TypedSSE(app, "/orders/:id/events", map[string]any{
		"status":  orderStatus{},
		"shipped": &orderShipment{},
		"note":    "",
	}, func(_ fiber.Ctx, req *orderRef, send *SSESender) error {
		if req.ID == 0 {
			return errors.New("unbound")
		}
		*sendErr = send.Send(42)
		if err := send.Send(orderStatus{State: "packed"}); err != nil {
			return err
		}
		if err := send.SendWithID("7", &orderShipment{Carrier: "post"}); err != nil {
			return err
		}
		return send.Send("since " + req.Since + " " + send.Stream().LastEventID())
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}), WithStrict())
	return app
}

func Test_OpenAPI_TypedSSESendsEventsNamedByType(t *testing.T) {
	t.Parallel()
	var sendErr error
	app := sseApp(t, &sendErr)
	req := apptest.Req(fiber.MethodGet, "/orders/3/events?since=today", apptest.WithHeader(fiber.HeaderLastEventID, "6"))
	resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, ":\n\n"+
		"event: status\ndata: {\"state\":\"packed\"}\n\n"+
		"id: 7\nevent: shipped\ndata: {\"carrier\":\"post\"}\n\n"+
		"event: note\ndata: since today 6\n\n")
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	require.ErrorIs(t, sendErr, ErrUnknownEvent)
	require.ErrorContains(t, sendErr, "int")
	require.ErrorIs(t, (&SSESender{}).Send(nil), ErrUnknownEvent)
}

func Test_OpenAPI_TypedSSEReadsTheRequestBeforeTheStream(t *testing.T) {
	t.Parallel()
	var sendErr error
	app := sseApp(t, &sendErr)
	resp := apptest.Expect(t, app, "/orders/3/events?admin=1", fiber.StatusBadRequest)
	require.Equal(t, "application/problem+json", resp.Header.Get(fiber.HeaderContentType), "an answer, not a stream")
	apptest.Expect(t, app, "/orders/x/events", fiber.StatusBadRequest)
}

func Test_OpenAPI_TypedSSEDocumentsItsEvents(t *testing.T) {
	t.Parallel()
	var sendErr error
	for _, version := range []string{"3.1.0", "3.2.0"} {
		spec := modelSpec(t, sseApp(t, &sendErr), Config{OpenAPIVersion: version})
		op := modelOperation(t, spec, "/orders/{id}/events", "get")
		require.Contains(t, chainParams(t, op), "path:id")
		require.Contains(t, chainParams(t, op), "query:since")
		require.Contains(t, chainResponses(t, op), "400", "WithStrict")
		media := requireMap(t, requireMap(t, rfResp(t, spec, "/orders/{id}/events", "get", "200")["content"])[fiber.MIMETextEventStream])
		var item map[string]any
		if version == "3.2.0" {
			item = requireMap(t, media["itemSchema"])
		} else {
			item = requireMap(t, requireMap(t, media["schema"])["items"])
		}
		variants := requireSlice(t, item["oneOf"])
		require.Len(t, variants, 3)
		titles := make([]any, len(variants))
		for i, v := range variants {
			titles[i] = requireMap(t, v)["title"]
		}
		require.Equal(t, []any{"note", "shipped", "status"}, titles, "sorted by name")
		shipped := requireMap(t, requireMap(t, variants[1])["properties"])
		require.Equal(t, map[string]any{"type": "string", "enum": []any{"shipped"}}, shipped["event"])
		require.Equal(t, componentRef("orderShipment"), shipped["data"])
		require.Equal(t, map[string]any{"type": "string"}, requireMap(t, requireMap(t, variants[0])["properties"])["data"])
		require.Contains(t, modelSchemas(t, spec), "orderStatus")
	}
}

func Test_OpenAPI_TypedSSEWithOneEvent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	TypedSSE(app, "/ticks", map[string]any{"tick": orderStatus{}}, func(_ fiber.Ctx, _ *Empty, send *SSESender) error {
		return send.Send(orderStatus{State: "1"})
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}), WithErrors(fiber.StatusServiceUnavailable))
	apptest.ExpectBody(t, app, "/ticks", fiber.StatusOK, ":\n\nevent: tick\ndata: {\"state\":\"1\"}\n\n")
	spec := modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"})
	media := requireMap(t, requireMap(t, rfResp(t, spec, "/ticks", "get", "200")["content"])[fiber.MIMETextEventStream])
	require.Equal(t, "tick", requireMap(t, media["itemSchema"])["title"], "one event needs no oneOf")
	require.Contains(t, chainResponses(t, modelOperation(t, spec, "/ticks", "get")), "503")
}

func Test_OpenAPI_TypedSSERejectsWhatCannotStream(t *testing.T) {
	t.Parallel()
	handler := func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil }
	events := map[string]any{"tick": orderStatus{}}
	for want, register := range map[string]func(){
		"openapi: TypedSSE needs at least one event": func() { TypedSSE(fiber.New(), "/", map[string]any{}, handler) },
		`openapi: TypedSSE event name "" must be non-empty, without line breaks or surrounding spaces`: func() {
			TypedSSE(fiber.New(), "/", map[string]any{"": orderStatus{}}, handler)
		},
		`openapi: TypedSSE event name "a\nb" must be non-empty, without line breaks or surrounding spaces`: func() {
			TypedSSE(fiber.New(), "/", map[string]any{"a\nb": orderStatus{}}, handler)
		},
		"openapi: TypedSSE event tick needs a value of the type of its data": func() {
			TypedSSE(fiber.New(), "/", map[string]any{"tick": nil}, handler)
		},
		"openapi: TypedSSE events a and b have the same data type openapi.orderStatus, so a sent value cannot name its event": func() {
			TypedSSE(fiber.New(), "/", map[string]any{"a": orderStatus{}, "b": &orderStatus{}}, handler)
		},
		"openapi: TypedSSE takes no WithStatus, WithProduces, WithResponseTransform or WithStrictBody, which shape a response or a body": func() {
			TypedSSE(fiber.New(), "/", events, handler, WithStatus(fiber.StatusCreated))
		},
	} {
		require.PanicsWithValue(t, want, register)
	}
}

func Test_OpenAPI_TypedSSEEventsAsTheyAreSent(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, `openapi: TypedSSE event name " note" must be non-empty, without line breaks or surrounding spaces`, func() {
		TypedSSE(fiber.New(), "/", map[string]any{" note": "", "note": orderStatus{}}, func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil }) //nolint:gocritic // mapKey: the spaces are the case under test
	})
	app := fiber.New()
	TypedSSE(app, "/", map[string]any{"note": "", "raw": []byte(nil), "json": json.RawMessage(nil)}, func(_ fiber.Ctx, _ *Empty, send *SSESender) error {
		note, raw, doc := "ready", []byte("hi"), json.RawMessage(`{"a":1}`)
		for _, data := range []any{&note, &raw, &doc} {
			if err := send.Send(data); err != nil {
				return err
			}
		}
		return nil
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}))
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, ":\n\nevent: note\ndata: ready\n\nevent: raw\ndata: hi\n\nevent: json\ndata: {\"a\":1}\n\n")
	spec := modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"})
	media := requireMap(t, requireMap(t, rfResp(t, spec, "/", "get", "200")["content"])[fiber.MIMETextEventStream])
	data := map[string]any{}
	for _, variant := range requireSlice(t, requireMap(t, media["itemSchema"])["oneOf"]) {
		v := requireMap(t, variant)
		data[v["title"].(string)] = requireMap(t, v["properties"])["data"] //nolint:errcheck,forcetypeassert // titles are strings
	}
	require.Equal(t, map[string]any{"type": "string"}, data["raw"], "a byte slice is sent as its text, not base64")
	require.Equal(t, map[string]any{}, data["json"], "raw JSON is any JSON value")
	require.Equal(t, map[string]any{"type": "string"}, data["note"])
}
