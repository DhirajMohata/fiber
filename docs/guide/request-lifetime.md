---
id: request-lifetime
title: ⏳ Request Lifetime
description: >-
  Find request data that outlives its handler with the requestlife analyzer
  and the fiberlint vet tool.
sidebar_position: 13
---

Fiber reuses each `Ctx` and its buffers once the handler chain returns. Most strings and byte slices you read from a context point into those buffers, so a value kept past the handler can change under you when the next request comes in. The [Zero Allocation](../intro.md#zero-allocation) section explains why.

The `requestlife` analyzer finds the places where request data, or the context itself, is kept longer than the handler that read it. It ships with Fiber as a [`go/analysis`](https://pkg.go.dev/golang.org/x/tools/go/analysis) pass and as the `fiberlint` command.

## Running fiberlint

Add the command as a tool of your module, then run it on your packages:

```bash
go get -tool github.com/gofiber/fiber/v3/cmd/fiberlint
go tool fiberlint ./...
```

`fiberlint` is also a vet tool, so it can run inside `go vet`:

```bash
go vet -vettool=$(go tool -n fiberlint) ./...
```

Run on its own, `fiberlint` loads every package your code depends on, the standard library included, and analyzes them in one process, so it can use about 3 GB of memory on a codebase the size of Fiber (2.7 GB on Fiber itself with `-test=false`, 3.7 GB with its tests). Under `go vet`, each package gets its own process and stays around 300 MB.

A tool dependency is built from the Fiber version in your `go.mod`, so the analyzer's getter table matches the Fiber you use. If you install it with `go install` instead, pin the same version as your app.

This program keeps the `User-Agent` header in a package-level variable:

```go title="main.go"
package main

import "github.com/gofiber/fiber/v3"

var lastAgent string

func main() {
    app := fiber.New()

    app.Get("/", func(c fiber.Ctx) error {
        lastAgent = c.Get(fiber.HeaderUserAgent)
        return nil
    })

    _ = app.Listen(":3000")
}
```

```text title="Output"
main.go:11:9: c.Get result outlives the request: stored in package-level variable lastAgent
main.go:11:21:  c.Get returns memory Fiber reuses after the handler
```

The first line is where the value escapes, and the second points at the call that read it.

Test files are checked too, so a test that keeps a value from a handler and checks it after `app.Test` shows up as well. `go tool fiberlint -test=false ./...` skips them, while `go vet` always checks them.

## What it reports

A finding needs a value read from the request, or the context itself, and a place that keeps it after the handler returns. This includes the strings that [`c.Bind()`](../api/bind.md) writes into your struct from headers, cookies, the query string and form fields, which are never copied, even with `Immutable`.

The places that keep a value are:

- a package-level variable, or a map, slice or struct reachable from one
- a variable declared outside the handler and written inside it, like a variable in a middleware constructor that every request shares
- the receiver of a handler method registered as a method value, like `app.Get("/", h.Show)`, since every request shares it
- a channel that is a package-level variable or declared outside the handler
- the app's [`State`](../api/state.md), through `app.State().Set`
- a goroutine that reads it and that the handler never waits for
- the callbacks of [`SendStreamWriter`](../api/ctx.md#sendstreamwriter) and [`Hijack`](../api/ctx.md#hijack), or of fasthttp's `SetBodyStreamWriter` and `Hijack`, which run after the handler returns, and a `time.AfterFunc` callback whose timer the handler never stops
- a function call that does one of the above with its argument, in your package or in another one

Values are followed through assignments, fields, maps, slices, closures and function calls.

```go title="Examples"
func previous() fiber.Handler {
    var last string
    return func(c fiber.Ctx) error {
        prev := last
        last = c.Path() // c.Path result outlives the request: stored in last, declared outside the handler
        return c.SendString(prev)
    }
}

app.Get("/job", func(c fiber.Ctx) error {
    go func() { // context c outlives the request: read by a goroutine that is never waited for
        process(c.Params("id"))
    }()
    return nil
})
```

## What it does not report

- Copies, such as `strings.Clone`, `utils.CopyString`, `bytes.Clone`, `string(b)`, `[]byte(s)`, `fmt.Sprintf` and `strconv.Quote`. A function counts as a copy when its body allocates the result, so your own helpers work too.
- Numbers, booleans and other values that hold no pointers, such as `len(c.Body())` or `fiber.Query[int](c, "page")`.
- Goroutines the handler waits for on every path to its return, by calling `Wait` on a `sync.WaitGroup` or `errgroup.Group` the goroutine uses (a deferred `Wait` counts) or by receiving from a channel it can reach, and goroutines that never read request data.
- Contexts handed over with [`Abandon`](../api/ctx.md#abandon), as the [timeout](../middleware/timeout.md) and [SSE](../middleware/sse.md) middleware do.
- Goroutines that only watch a context for cancellation through `Done`, `Err` or `Deadline`, as database drivers like pgx do (a `Ctx` is never canceled), and passing `c` to the standard library as a `context.Context`, as in `context.WithTimeout(c, d)` or `db.QueryContext(c, query)`. A goroutine you start that reads `c` some other way, like `c.Value(key)`, and that nothing waits for is still reported.
- A map entry the handler deletes before it returns, like a table of requests in flight: with a deferred `delete`, a deferred function literal that calls it, or a deferred function of your package that deletes its argument from the same package-level map, like `defer unregister(id)`.
- Structs that `c.Bind().Body` decodes from JSON, XML, CBOR or msgpack, since those decoders allocate new strings.
- Requests sent with Fiber's [client](../client/rest.md), which copies the request before its goroutine starts, so `client.Get(url, client.Config{Ctx: c, Header: h})` with request data in `h` is fine.
- [`c.Context()`](./context.md#using-context-outside-the-handler), which returns the context you set with `SetContext` (`context.Background()` by default) and stays valid after the handler.

Functions that can return their input unchanged, like `strings.TrimSpace`, `strings.ToUpper` or `strings.Join` (which returns a lone element), don't count as copies, so their result is still reported when it escapes. Neither does `+` between strings, since Go returns the only non-empty operand as it is: `c.Get("A") + c.Get("B")` is reported, while `"id=" + c.Get("A")` always copies. Functions with no Go body, like `maps.Clone`, don't count either: their result is treated as holding what they were given, so keeping `maps.Clone(c.Queries())` is reported.

## Limitations

Some leaks are missed:

- calls through interfaces or function values (range-over-func loops included), and reflection
- `sync.Map`, `atomic.Value`, `atomic.Pointer` and the standard library's own package-level variables
- values passed from one handler to the next with `c.Locals`, or kept through a function that returns a package-level variable, like `Default().Set(k, v)`
- `c.IP()` with `TrustProxy`, which can return a header Fiber reuses
- a header added to an outgoing gRPC context with `metadata.AppendToOutgoingContext`, so the [hpack crash from the FAQ](../extra/faq.md#panic-id-evictcount-hpack-grpc) only shows up when the value goes straight into a shared encoder
- form bodies bound through `c.Bind().Body` (`c.Bind().Form` is checked)
- data passed in a function's 65th parameter or later
- a function too big for the analyzer's work limit: it gets no findings, and calls to it count as calls to unknown code. If it takes a context, fiberlint reports that it is too large to check.

Some safe code is reported:

- a struct passed to a function is followed whole, so a helper that keeps one field is reported if any field holds request data
- the same goes for a pointer a function of yours returns: keeping a field of `parse(c)` that `parse` copied is reported when another field holds request data
- fields are kept apart four levels deep; below that, the fields of a nested struct share one slot

### When a goroutine counts as waited for

- Every path from the `go` statement to a return receives from a channel or calls `sync.WaitGroup.Wait` on something the goroutine can reach, calls a function that does (like `errgroup.Group.Wait`), or hands the context over with `Abandon`. A `Wait` deferred before the `go` counts too, also inside a deferred function literal.
- A loop that receives or waits joins the goroutines started before it, so `for range xs { <-res }`, `for range n { <-res }` and a loop over a map are fine, as long as the loop ends through its own condition. A `return`, `break` or `goto` out of the middle is reported, and so is a single receive after a loop that starts several goroutines.
- Each receive outside a loop joins one goroutine, so two `go` statements need two receives: `go a(); go b(); <-res` is reported, since the slower one still runs.
- A loop around a `select` whose cases all receive from channels the handler made counts the same way. Otherwise only the branches of `select` cases that receive from such a channel count, so a timeout or `default` branch that returns is reported.
- Receiving from `ctx.Done()` waits for a goroutine that can call the `cancel` that `context.WithCancel` returned with `ctx`, as in `defer cancel()` inside the goroutine, when the parent is never done by itself: `context.Background()`, `context.TODO()` or `c`. A context with a timeout or deadline, or one made from `c.Context()`, can be done first, so its `Done` doesn't count.
- A path where the call that started the goroutine returned an error is skipped, and the analyzer doesn't check that the goroutine actually sends or calls `Done`.

## Immutable apps

With `Config.Immutable` enabled, Fiber copies the strings and byte slices its getters return, so they are safe to keep. Pass `-immutable` so the analyzer only reports what Immutable does not cover: the context itself, objects such as `c.Request()` and `c.Response()`, the response body from `c.Res().Body()`, and the strings `c.Bind()` writes from headers, cookies, the query string and form fields.

```bash
go tool fiberlint -immutable ./...
go vet -vettool=$(go tool -n fiberlint) -immutable ./...
```

## Fixing a finding

Copy the value into a new variable or struct before you keep it:

```go title="main.go"
app.Get("/", func(c fiber.Ctx) error {
    lastAgent = strings.Clone(c.Get(fiber.HeaderUserAgent))
    return nil
})
```

The analyzer doesn't track the order of writes, so copying a value over itself, like `q.Name = strings.Clone(q.Name)`, still reports what was there before.

When a goroutine needs request data, read and copy it in the handler and pass the copy, or wait for the goroutine before returning. Never pass `c` itself to a goroutine that may outlive the handler.

## Using the analyzer

The analyzer is exported as `requestlife.Analyzer`, so it can run next to your own analyzers in a [`multichecker`](https://pkg.go.dev/golang.org/x/tools/go/analysis/multichecker):

```go title="main.go"
package main

import (
    "github.com/gofiber/fiber/v3/analyzer/requestlife"
    "golang.org/x/tools/go/analysis/multichecker"
)

func main() {
    multichecker.Main(requestlife.Analyzer)
}
```
