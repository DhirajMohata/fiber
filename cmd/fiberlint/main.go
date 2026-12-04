// Command fiberlint runs Fiber's static analyzers.
//
// It reports request data that outlives its handler (see package
// github.com/gofiber/fiber/v3/analyzer/requestlife). Run it on its own:
//
//	fiberlint ./...
//
// or through go vet:
//
//	go vet -vettool=$(which fiberlint) ./...
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/gofiber/fiber/v3/analyzer/requestlife"
)

func main() { singlechecker.Main(requestlife.Analyzer) }
