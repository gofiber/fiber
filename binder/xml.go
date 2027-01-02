package binder

import (
	"fmt"

	"github.com/gofiber/fiber/v3/internal/xmlcycle"
	"github.com/gofiber/utils/v2"
)

// XMLBinding is the XML binder for XML request body.
type XMLBinding struct {
	XMLDecoder utils.XMLUnmarshal
}

// Name returns the binding name.
func (*XMLBinding) Name() string {
	return "xml"
}

// Bind parses the request body as XML and returns the result.
func (b *XMLBinding) Bind(body []byte, out any) error {
	// The client picks XML for any type a route binds, and a stack overflow ends the server.
	err := xmlcycle.CheckUnmarshal(out)
	if err == nil {
		err = decodeBody(b.XMLDecoder, body, out)
	}
	if err != nil {
		return fmt.Errorf("failed to unmarshal xml: %w", err)
	}

	return nil
}

// Reset resets the XMLBinding binder.
func (b *XMLBinding) Reset() {
	b.XMLDecoder = nil
}
