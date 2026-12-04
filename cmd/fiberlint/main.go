// Command fiberlint reports Fiber request data that escapes the handler which read it.
//
// Run it through go vet, which also covers test files:
//
//	go install github.com/gofiber/fiber/v3/cmd/fiberlint@latest
//	go vet -vettool=$(which fiberlint) ./...
//
// or on its own, as fiberlint ./... . See the requestlife package for what it reports and how to silence an
// intentional escape.
package main

import (
	"github.com/gofiber/fiber/v3/analyzer/requestlife"
	"golang.org/x/tools/go/analysis/singlechecker"
)

func main() {
	singlechecker.Main(requestlife.Analyzer)
}
