//go:build go1.27 && goexperiment.jsonv2

package openapi

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
)

type roleRequest struct {
	Role string `json:"role"`
	Page int    `query:"page"`
}

func (r *roleRequest) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type plain roleRequest
	if err := json.UnmarshalDecode(dec, (*plain)(r)); err != nil {
		return err
	}
	if r.Role == "owner" {
		return errors.New("role must not be owner")
	}
	return nil
}

func Test_OpenAPI_TypedHonorsTheRequestsOwnUnmarshalJSONFrom(t *testing.T) {
	t.Parallel()
	type nestedRequest struct {
		Member roleRequest `json:"member"`
	}
	app := fiber.New()
	echo := func(_ fiber.Ctx, req *roleRequest) (*roleRequest, error) { return req, nil }
	Typed(app, fiber.MethodPost, "/lenient", echo)
	Typed(app, fiber.MethodPost, "/strict", echo, WithStrictBody())
	Typed(app, fiber.MethodPost, "/nested", func(_ fiber.Ctx, req *nestedRequest) (*roleRequest, error) { return &req.Member, nil })
	for _, path := range []string{"/lenient", "/strict"} {
		apptest.Expect(t, app, rfJSONPost(path, `{"role":"owner"}`), fiber.StatusBadRequest)
		apptest.ExpectBody(t, app, rfJSONPost(path, `{"role":"viewer","Page":7}`), fiber.StatusOK, `{"role":"viewer","Page":0}`)
	}
	apptest.Expect(t, app, rfJSONPost("/nested", `{"member":{"role":"owner"}}`), fiber.StatusBadRequest)
	apptest.ExpectBody(t, app, rfJSONPost("/nested", `{"member":{"role":"viewer","Page":7}}`), fiber.StatusOK, `{"role":"viewer","Page":0}`)
}
