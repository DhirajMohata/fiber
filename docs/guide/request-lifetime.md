---
id: request-lifetime
title: ⏳ Request Lifetime
description: >-
  Find request data that outlives its handler with the requestlife analyzer
  and the fiberlint vet tool.
sidebar_position: 13
---

Fiber reuses each `Ctx` and its buffers once the handler chain returns. Most strings and byte slices you read from a context point into those buffers, so a value you keep can change when the next request comes in. [Zero Allocation](../intro.md#zero-allocation) explains why.

The `requestlife` analyzer finds request data, or the context itself, kept past the handler that read it. It ships with Fiber as a [`go/analysis`](https://pkg.go.dev/golang.org/x/tools/go/analysis) pass and as the `fiberlint` command.

## Running fiberlint

Add it as a tool of your module and run it:

```bash
go get -tool github.com/gofiber/fiber/v3/cmd/fiberlint
go tool fiberlint ./...
```

Or run it through `go vet`:

```bash
go vet -vettool=$(go tool -n fiberlint) ./...
```

Standalone, `fiberlint` loads every dependency, the standard library included, into one process. Expect about 3 GB on a codebase the size of Fiber (2.7 GB on Fiber itself with `-test=false`, 3.7 GB with its tests). Under `go vet` each package gets its own process, around 300 MB.

A tool dependency builds from the Fiber version in your `go.mod`, so the analyzer's getter table matches your Fiber. If you use `go install` instead, pin the same version as your app.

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

The first line is where the value escapes, the second is the call that read it.

Test files are checked too, so a test that keeps a value from a handler and checks it after `app.Test` gets reported. `go tool fiberlint -test=false ./...` skips them; `go vet` always checks them.

## What it reports

A finding needs a value read from the request, or the context itself, and a place that keeps it after the handler returns. That includes the strings [`c.Bind()`](../api/bind.md) writes into your struct from headers, cookies, the query string and form fields. Those are never copied, even with `Immutable`.

Places that keep a value:

- a package-level variable, or a map, slice or struct reachable from one
- a variable declared outside the handler and written inside it, like one in a middleware constructor
- the receiver of a handler method registered as a method value, like `app.Get("/", h.Show)`
- a channel that is package-level or declared outside the handler
- the app's [`State`](../api/state.md), through `app.State().Set`
- a goroutine that reads it and that the handler never waits for
- callbacks that run after the handler: [`SendStreamWriter`](../api/ctx.md#sendstreamwriter) and [`Hijack`](../api/ctx.md#hijack), fasthttp's `SetBodyStreamWriter` and `Hijack`, and `time.AfterFunc` when the handler never stops the timer
- a function call, in any package, that does one of the above with its argument

Values are followed through assignments, fields, maps, slices, closures and calls.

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

- Copies, like `strings.Clone`, `utils.CopyString`, `string(b)`, `[]byte(s)` or `fmt.Sprintf`. Any function whose body allocates its result counts, your own helpers included.
- Values with no pointers, like `len(c.Body())` or `fiber.Query[int](c, "page")`.
- Goroutines the handler [waits for](#when-a-goroutine-counts-as-waited-for), and goroutines that never read request data.
- Contexts handed over with [`Abandon`](../api/ctx.md#abandon), as the [timeout](../middleware/timeout.md) and [SSE](../middleware/sse.md) middleware do.
- Goroutines that only watch a context through `Done`, `Err` or `Deadline`, like pgx's (a `Ctx` is never canceled), and passing `c` to the standard library as a `context.Context`, as in `context.WithTimeout(c, d)` or `db.QueryContext(c, query)`. A goroutine of yours that reads `c` some other way, like `c.Value(key)`, is still reported if nothing waits for it.
- A map entry the handler deletes before returning, like a table of in-flight requests: a deferred `delete`, a deferred func literal that calls it, or a deferred function of your package that deletes its argument from the same package-level map, like `defer unregister(id)`.
- Structs `c.Bind().Body` decodes from JSON, XML, CBOR or msgpack. Those decoders allocate new strings.
- Requests sent with Fiber's [client](../client/rest.md), which copies the request before its goroutine starts. `client.Get(url, client.Config{Ctx: c, Header: h})` with request data in `h` is fine.
- [`c.Context()`](./context.md#using-context-outside-the-handler), which returns the context you set with `SetContext` (`context.Background()` by default) and stays valid after the handler.

These are not copies, so their result is still reported when it escapes:

- functions that can return their input as is, like `strings.TrimSpace`, `strings.ToUpper` or `strings.Join` with one element
- `+` between strings, since Go returns the only non-empty operand unchanged: `c.Get("A") + c.Get("B")` is reported, `"id=" + c.Get("A")` always copies
- functions with no Go body, like `maps.Clone`, which are treated as returning what they got: keeping `maps.Clone(c.Queries())` is reported

## Limitations

Missed leaks:

- calls through interfaces or function values (range-over-func loops included), and reflection
- `sync.Map`, `sync.Pool`, `atomic.Value`, `atomic.Pointer` and the standard library's own package-level variables
- values passed between handlers with `c.Locals`, or kept through a function that returns a package-level variable, like `Default().Set(k, v)`
- `c.IP()` with `TrustProxy`, which can return a header Fiber reuses
- headers added to an outgoing gRPC context with `metadata.AppendToOutgoingContext`, so the [hpack crash from the FAQ](../extra/faq.md#panic-id-evictcount-hpack-grpc) only shows up when the value goes straight into a shared encoder
- form bodies bound through `c.Bind().Body` (`c.Bind().Form` is checked)
- data passed in a function's 65th parameter or later
- functions too big for the analyzer's work limit. They get no findings, and calls to them count as calls to unknown code. If one takes a context, fiberlint reports it as too large to check.

False positives:

- a struct passed to a function is followed whole, so a helper that keeps one field gets reported if any field holds request data
- same for a pointer your function returns: keeping a field of `parse(c)` that `parse` copied is reported when another field holds request data
- fields are tracked separately four levels deep; below that, a nested struct's fields share one slot
- sending request data to a worker on a package-level channel, even when the handler waits for its reply

### When a goroutine counts as waited for

- Every path from the `go` statement to a return receives from a channel or calls `sync.WaitGroup.Wait` on something the goroutine can reach, calls a function that does (like `errgroup.Group.Wait`), or hands the context over with `Abandon`. A `Wait` deferred before the `go` counts too, inside a deferred func literal as well.
- A loop that receives or waits joins the goroutines started before it, so `for range xs { <-res }`, `for range n { <-res }` and a loop over a map are fine, as long as the loop ends through its own condition. A `return`, `break` or `goto` out of the middle is reported, and so is a single receive after a loop that starts several goroutines.
- Outside a loop, each receive joins one goroutine. `go a(); go b(); <-res` is reported, since the slower one is still running.
- A loop around a `select` whose cases all receive from channels the handler made works like a receiving loop. Otherwise only `select` cases that receive from such a channel count, so a timeout or `default` branch that returns is reported.
- Receiving from `ctx.Done()` waits for a goroutine that can call the `cancel` from the same `context.WithCancel`, like a `defer cancel()` inside the goroutine, when the parent is never done by itself: `context.Background()`, `context.TODO()` or `c`. A context with a timeout or deadline, or one made from `c.Context()`, can be done first, so its `Done` doesn't count.
- A helper that returns what its goroutine answers on, like a channel, leaves it to the caller: `<-start(c)` waits, `start(c)` alone is reported at the call.
- Paths where the call that started the goroutine returned an error are skipped. The analyzer doesn't check that the goroutine actually sends or calls `Done`.

## Immutable apps

With `Config.Immutable`, Fiber copies the strings and byte slices its getters return, so they're safe to keep. Pass `-immutable` to report only what Immutable doesn't cover: the context itself, objects like `c.Request()` and `c.Response()`, the response body from `c.Res().Body()`, and the strings `c.Bind()` writes from headers, cookies, the query string and form fields.

```bash
go tool fiberlint -immutable ./...
go vet -vettool=$(go tool -n fiberlint) -immutable ./...
```

## Fixing a finding

Copy the value before you keep it:

```go title="main.go"
app.Get("/", func(c fiber.Ctx) error {
    lastAgent = strings.Clone(c.Get(fiber.HeaderUserAgent))
    return nil
})
```

The analyzer ignores the order of writes, so copying a value over itself, like `q.Name = strings.Clone(q.Name)`, still reports the old value.

If a goroutine needs request data, copy it in the handler and pass the copy, or wait for the goroutine before returning. Never pass `c` to a goroutine that can outlive the handler.

## Using the analyzer

`requestlife.Analyzer` is exported, so you can run it next to your own analyzers in a [`multichecker`](https://pkg.go.dev/golang.org/x/tools/go/analysis/multichecker):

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
