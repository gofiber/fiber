// Package precision holds code that must not be reported, next to the
// nearest case that must: the analyzer reports only what it can prove.
package precision

import (
	"errors"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

type record struct {
	id   string
	name string
}

type session struct {
	c    fiber.Ctx
	id   string
	name string
}

type input struct {
	Name string `query:"name"`
	Role string `query:"role"`
}

var (
	text    string
	failure error
	errBad  = errors.New("bad header")
)

func use(...any) {}

// One field with request data says nothing about the other fields.
func fields(c fiber.Ctx) error {
	r := record{id: utils.CopyString(c.Params("id")), name: c.Query("name")}
	text = r.id
	text = r.name // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	go use(r.id)
	go use(r) // want `request data from Ctx.Query escapes the handler: used by a goroutine that is not waited for`

	var both record
	both.id = c.Params("id")
	both.name = c.Query("name")
	text = both.id   // want `request data from Ctx.Params escapes the handler: stored in package-level variable "text"`
	text = both.name // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`

	list := []record{{id: utils.CopyString(c.Params("id")), name: c.Query("name")}}
	text = list[0].id
	text = list[0].name // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`

	p := &record{name: c.Query("name")}
	text = p.id
	text = p.name // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	return nil
}

// A value that replaces the request data ends the trail.
func overwrites(c fiber.Ctx) error {
	id := c.Params("id")
	id = utils.CopyString(id)
	go func() { use(id) }()

	var in input
	if err := c.Bind().Query(&in); err != nil {
		return err
	}
	in.Name = strings.Clone(in.Name)
	text = in.Name
	text = in.Role // want `request data from Bind.Query escapes the handler: stored in package-level variable "text"`

	r := record{name: c.Query("name")}
	r.name = "constant"
	text = r.name
	return nil
}

// A store to a field replaces all that the field held.
func replaced(c fiber.Ctx) error {
	var s session
	s.c = c
	s.c = nil
	go use(s)
	return nil
}

// A copy of a struct holds what each field of the struct holds.
func copied(c fiber.Ctx) error {
	var s session
	s.c = c
	s.id = c.Query("id")
	s.name = c.Query("name")
	twin := s
	text = twin.id   // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	text = twin.name // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	go use(twin.c)   // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`
	return nil
}

// A read that comes before the request data does not see it.
func order(c fiber.Ctx) error {
	var r record
	text = r.name
	r.name = c.Query("name")

	var other record
	other.id = c.Query("id")
	text = other.name
	other.name = c.Query("name")

	var in input
	if err := c.Bind().Query(&in); err != nil {
		return err
	}
	text = in.Name // want `request data from Bind.Query escapes the handler: stored in package-level variable "text"`
	in.Name = strings.Clone(in.Name)
	go use(in) // want `request data from Bind.Query escapes the handler: used by a goroutine that is not waited for`

	clean := record{name: c.Query("name")}
	clean.name = "constant"
	go use(clean)

	shared := utils.CopyString(c.Query("q"))
	text = shared
	shared = c.Query("other")
	go func() { use(shared) }() // want `request data from Ctx.Query escapes the handler: used by a goroutine that is not waited for`
	return nil
}

func header(c fiber.Ctx) string { return c.Get("X-Name") }

// A read between two stores sees the first one, also when the analyzer
// learns late that the first one stores request data.
func between(c fiber.Ctx) error {
	var r record
	r.name = header(c)
	text = r.name // want `request data from precision.header escapes the handler: stored in package-level variable "text"`
	r.name = c.Query("name")
	return nil
}

// A function literal writes a shared variable at any time once it is made.
func literal(c fiber.Ctx) error {
	var late string
	text = late
	set := func() { late = c.Query("q") }
	late = "constant"
	set()
	text = late // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`

	var early string
	read := func() { text = early } // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	early = c.Query("q")
	read()
	return nil
}

// A value that was there before the request data does not.
func defaults(c fiber.Ctx) error {
	name := "anonymous"
	if q := c.Query("name"); q != "" {
		name = q
	}
	go func() { use(name) }() // want `request data from Ctx.Query escapes the handler: used by a goroutine that is not waited for`

	in := input{Role: "guest"}
	if err := c.Bind().Query(&in); err != nil {
		return err
	}
	text = in.Role // want `request data from Bind.Query escapes the handler: stored in package-level variable "text"`
	return nil
}

func split(header string) (string, error) {
	if _, token, ok := strings.Cut(header, " "); ok {
		return token, nil
	}
	return "", errBad
}

func pair(c fiber.Ctx) (string, string) {
	return utils.CopyString(c.Params("id")), c.Query("name")
}

// One result with request data says nothing about the other results.
func results(c fiber.Ctx) error {
	file, err := c.FormFile("doc")
	failure = err
	go use(file) // want `Ctx.FormFile escapes the handler: used by a goroutine that is not waited for`

	scheme, credentials := c.Authorization()
	text = scheme      // want `request data from Ctx.Authorization escapes the handler: stored in package-level variable "text"`
	text = credentials // want `request data from Ctx.Authorization escapes the handler: stored in package-level variable "text"`

	token, err := split(c.Get("Authorization"))
	failure = err
	text = token // want `request data from Ctx.Get escapes the handler: stored in package-level variable "text"`

	id, name := pair(c)
	text = id
	text = name // want `request data from precision.pair escapes the handler: stored in package-level variable "text"`
	return nil
}

func load(c fiber.Ctx, out *string) {
	if out != nil {
		*out = c.Query("q")
	}
}

// An argument that is no variable has nothing to follow.
func optional(c fiber.Ctx) error {
	load(c, nil)
	if err := c.Bind().Query(nil); err != nil {
		return err
	}
	var q string
	load(c, &q)
	text = q // want `request data from precision.load escapes the handler: stored in package-level variable "text"`
	return nil
}

// A function literal in code that cannot run is never made.
func unreachable(c fiber.Ctx) error {
	var last string
	use(last)
	return nil
	defer func() { last = c.Query("q") }()
	return nil
}
