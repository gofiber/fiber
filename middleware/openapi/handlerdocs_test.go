package openapi_test

// Tests for handlerdocs.go through the file the openapidoc generator wrote for the fixture package, which
// registers its documentation when the package is imported. An external test package, as the fixture imports
// the middleware.

import (
	"encoding/json"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/openapi"
	"github.com/gofiber/fiber/v3/middleware/openapi/internal/docgen/fixture"

	"github.com/stretchr/testify/require"
)

type generatedOperation struct {
	Summary     string   `json:"summary"`
	Description string   `json:"description"`
	OperationID string   `json:"operationId"` //nolint:tagliatelle // the key OpenAPI names it with
	Tags        []string `json:"tags"`
	Deprecated  bool     `json:"deprecated"`
}

func generatedOperations(t *testing.T, app *fiber.App, cfg ...openapi.Config) map[string]map[string]generatedOperation {
	t.Helper()
	data, err := openapi.Generate(app, cfg...)
	require.NoError(t, err)
	var doc struct {
		Paths map[string]map[string]generatedOperation `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	return doc.Paths
}

func Test_OpenAPI_HandlerDocsDocumentRoutes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	server := &fixture.Server{}
	app.Get("/pets", fixture.ListPets)
	app.Get("/pets/:id", fixture.GetPet) //nolint:staticcheck // SA1019: the deprecated handler is the case under test
	app.Post("/pets", server.CreatePet)
	app.Get("/health", server.Health)
	app.Get("/generic", fixture.Generic[int])
	openapi.Typed(app, fiber.MethodPut, "/pets", fixture.AddPet, openapi.WithMiddleware(func(c fiber.Ctx) error { return c.Next() }))
	app.Get("/undocumented", fixture.Undocumented)
	openapi.Doc(app.Get("/own", fixture.ListPets)).Summary("Own summary").Tags("own").OperationID("own")
	paths := generatedOperations(t, app)

	require.Equal(t, generatedOperation{
		Summary:     "Returns every pet in the shop",
		Description: "The list is sorted by name and holds:\n\n  - cats\n  - dogs",
		OperationID: "getPets",
		Tags:        []string{"pets", "shop"},
	}, paths["/pets"]["get"])
	require.Equal(t, generatedOperation{
		Summary:     "Returns one pet",
		Description: "It answers 404 for an unknown ID.\n\nDeprecated: list the pets with ListPets instead.",
		OperationID: "fetchPet",
		Deprecated:  true,
	}, paths["/pets/{id}"]["get"])
	require.Equal(t, "Adds a pet to the shop", paths["/pets"]["post"].Summary, "a pointer-receiver method value")
	require.Equal(t, "Reports that the shop is up", paths["/health"]["get"].Summary, "a value method through a pointer")
	require.Equal(t, "Answers with the name of T", paths["/generic"]["get"].Summary, "an instantiated generic function")
	require.Equal(t, "Adds a pet from its typed request", paths["/pets"]["put"].Summary, "the handler Typed was given")
	require.Equal(t, "Undocumented", paths["/undocumented"]["get"].Summary, "the name, without documentation")
	require.Equal(t, generatedOperation{
		Summary:     "Own summary",
		Description: "The list is sorted by name and holds:\n\n  - cats\n  - dogs",
		OperationID: "own",
		Tags:        []string{"own"},
	}, paths["/own"]["get"], "what the route sets wins")
}

func Test_OpenAPI_HandlerDocsApplyWithoutHandlerSummaries(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/pets", fixture.ListPets)
	app.Get("/undocumented", fixture.Undocumented)
	paths := generatedOperations(t, app, openapi.Config{DisableHandlerSummaries: true})
	require.Equal(t, "Returns every pet in the shop", paths["/pets"]["get"].Summary, "a doc comment is no Go name")
	require.Equal(t, "GET /undocumented", paths["/undocumented"]["get"].Summary)
}

func Test_OpenAPI_RegisterHandlerDocs(t *testing.T) {
	t.Parallel()
	tags := []string{"a"}
	// Names unique to this test: the registry is shared by every test of the package.
	openapi.RegisterHandlerDocs(map[string]openapi.HandlerDoc{
		"example.test/registry.F[...]":     {Summary: "Generic", Tags: tags},
		"example.test/registry.(*T).M-fm":  {Summary: "Method value"},
		"example.test/registry.Replaced":   {Summary: "Old"},
		"example.test/registry.Untouched":  {Summary: "Kept"},
		"example.test/registry.Replaced-x": {Summary: "Other"},
	})
	openapi.RegisterHandlerDocs(map[string]openapi.HandlerDoc{"example.test/registry.Replaced": {Summary: "New"}})
	tags[0] = "changed"
	for name, summary := range map[string]string{
		"example.test/registry.F":         "Generic",
		"example.test/registry.F[int]":    "Generic",
		"example.test/registry.(*T).M":    "Method value",
		"example.test/registry.(*T).M-fm": "Method value",
		"example.test/registry.Replaced":  "New",
		"example.test/registry.Untouched": "Kept",
	} {
		doc, ok := openapi.HandlerDocOf(name)
		require.True(t, ok, name)
		require.Equal(t, summary, doc.Summary, name)
	}
	doc, ok := openapi.HandlerDocOf("example.test/registry.F")
	require.True(t, ok)
	require.Equal(t, []string{"a"}, doc.Tags, "the registry keeps its own copy")
	_, ok = openapi.HandlerDocOf("example.test/registry.Missing")
	require.False(t, ok)
	_, ok = openapi.HandlerDocOf("")
	require.False(t, ok)
}
