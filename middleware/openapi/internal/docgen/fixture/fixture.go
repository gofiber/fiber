// Package fixture holds handlers whose doc comments the openapidoc generator registers, for the tests of the
// generator and of the middleware.
package fixture

//go:generate go run ../../../cmd/openapidoc

import (
	"github.com/gofiber/fiber/v3"
)

// ListPets returns every pet in the shop.
//
// The list is sorted by name and holds:
//
//   - cats
//   - dogs
//
//openapi:tags pets, shop
func ListPets(c fiber.Ctx) error { return c.SendString("pets") }

// GetPet returns one pet. It answers 404 for an unknown ID.
//
// Deprecated: list the pets with ListPets instead.
//
//openapi:id fetchPet
func GetPet(c fiber.Ctx) error { return c.SendString(c.Params("id")) }

// Server serves the shop.
type Server struct{ Name string }

// CreatePet adds a pet to the shop.
func (s *Server) CreatePet(c fiber.Ctx) error { return c.SendString(s.Name) }

// Health reports that the shop is up.
func (s Server) Health(c fiber.Ctx) error { return c.SendString(s.Name) }

// Generic answers with the name of T.
func Generic[T any](c fiber.Ctx) error {
	var zero T
	return c.JSON(zero)
}

// PetRequest is the body that adds a pet.
type PetRequest struct {
	Name string `json:"name"`
}

// Pet is a pet of the shop.
type Pet struct {
	Name string `json:"name"`
}

// AddPet adds a pet from its typed request.
func AddPet(_ fiber.Ctx, req *PetRequest) (*Pet, error) { return &Pet{Name: req.Name}, nil }

// helper is documented, but is no handler.
func helper() string { return "" }

func Undocumented(c fiber.Ctx) error { return c.SendString(helper()) } //nolint:revive // a handler without a doc comment
