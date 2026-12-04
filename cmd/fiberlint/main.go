// Command fiberlint reports request data that outlives its handler (see
// package github.com/gofiber/fiber/v3/analyzer/requestlife). Add it as a tool
// of the module that uses Fiber, so it matches the Fiber version there:
//
//	go get -tool github.com/gofiber/fiber/v3/cmd/fiberlint
//
// Then run it on its own:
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
