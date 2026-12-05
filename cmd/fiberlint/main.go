// Command fiberlint reports Fiber request data that is still reachable after
// the handler has returned.
//
// It works as a vet tool and on its own:
//
//	go vet -vettool=$(which fiberlint) ./...
//	fiberlint ./...
package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/gofiber/fiber/v3/analyzer/requestlife"
)

func main() {
	multichecker.Main(requestlife.Analyzer)
}
