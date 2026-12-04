// Command fiberlint reports Fiber request data that outlives its handler (see
// analyzer/requestlife). Add it as a tool of your module so it matches your
// Fiber version:
//
//	go get -tool github.com/gofiber/fiber/v3/cmd/fiberlint
//
// Run it standalone:
//
//	go tool fiberlint ./...
//
// or through go vet:
//
//	go vet -vettool=$(go tool -n fiberlint) ./...
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/gofiber/fiber/v3/analyzer/requestlife"
)

func main() { singlechecker.Main(requestlife.Analyzer) }
