// Package leaks keeps request data past the handler in every way the
// analyzer reports.
package leaks

import (
	"bufio"
	"context"
	"errors"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"

	"helpers"
)

var (
	lastAgent string
	lastBody  []byte
	lastCtx   fiber.Ctx
	lastReq   *fasthttp.Request
	lastErr   error
	hook      func()
	hits      = map[string]int{}
	paths     []string
	jobs      = make(chan []byte, 8)
	cfg       struct{ last string }
	holder    *state
)

type state struct{ c fiber.Ctx }

func register(app *fiber.App) {
	app.Get("/store", func(c fiber.Ctx) error {
		lastAgent = c.Get("User-Agent") // want `c\.Get result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/map", func(c fiber.Ctx) error {
		hits[c.Path()]++ // want `c\.Path result outlives the request: stored in package-level variable hits`
		return nil
	})
	app.Get("/append", func(c fiber.Ctx) error {
		paths = append(paths, c.Params("id")) // want `c\.Params result outlives the request: stored in package-level variable paths`
		return nil
	})
	app.Get("/field", func(c fiber.Ctx) error {
		cfg.last = c.Query("q") // want `c\.Query result outlives the request: stored in package-level variable cfg`
		return nil
	})
	app.Get("/send", func(c fiber.Ctx) error {
		jobs <- c.Body() // want `c\.Body result outlives the request: sent on a channel in package-level variable jobs`
		return nil
	})
	app.Get("/ctx", func(c fiber.Ctx) error {
		lastCtx = c // want `context c outlives the request: stored in package-level variable lastCtx`
		return nil
	})
	app.Get("/holder", func(c fiber.Ctx) error {
		holder = &state{c: c} // want `context c outlives the request: stored in package-level variable holder`
		return nil
	})
	app.Get("/request", func(c fiber.Ctx) error {
		lastReq = c.Request() // want `c\.Request result outlives the request: stored in package-level variable lastReq`
		return nil
	})
	app.Get("/peek", func(c fiber.Ctx) error {
		lastBody = c.Request().Header.Peek("X-Token") // want `c\.Request result outlives the request: stored in package-level variable lastBody`
		return nil
	})
	app.Get("/res", func(c fiber.Ctx) error {
		lastBody = c.Res().Body() // want `c\.Res\(\)\.Body result outlives the request: stored in package-level variable lastBody`
		return nil
	})
	app.Get("/phi", func(c fiber.Ctx) error {
		v := c.Get("X-Mode")
		if v == "" {
			v = "default"
		}
		lastAgent = v // want `c\.Get result outlives the request`
		return nil
	})
	app.Get("/tuple", func(c fiber.Ctx) error {
		_, credentials := c.Authorization()
		lastAgent = credentials // want `c\.Authorization result outlives the request`
		return nil
	})
	app.Get("/generic", func(c fiber.Ctx) error {
		lastAgent = fiber.Params[string](c, "id") // want `fiber\.Params\[string\] result outlives the request`
		return nil
	})
	app.Get("/getstring", func(c fiber.Ctx) error {
		// GetString only copies when Immutable is set.
		lastAgent = c.App().GetString(c.Get("X")) // want `c\.Get result outlives the request`
		return nil
	})
	app.Get("/std", func(c fiber.Ctx) error {
		lastAgent = strings.TrimSpace(c.Get("X"))       // want `c\.Get result outlives the request`
		lastErr = errors.New(c.Query("reason"))         // want `c\.Query result outlives the request: stored in package-level variable lastErr`
		lastAgent = strings.ToUpper(c.Get("X-Upper"))   // want `c\.Get result outlives the request`
		lastAgent, _, _ = strings.Cut(c.Path(), "/")    // want `c\.Path result outlives the request`
		return nil
	})
	app.Get("/closure", func(c fiber.Ctx) error {
		hook = func() { _ = c.Path() } // want `context c outlives the request: stored in package-level variable hook`
		return nil
	})
	app.Get("/go", func(c fiber.Ctx) error {
		go func() { // want `context c outlives the request: used by a goroutine that is never waited for`
			_ = c.Path()
		}()
		go process(c.Get("X")) // want `c\.Get result outlives the request: used by a goroutine that is never waited for`
		go work(c)             // want `context c outlives the request: used by a goroutine that is never waited for`
		return nil
	})
	app.Get("/stream", func(c fiber.Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) { // want `context c outlives the request: used by the SendStreamWriter callback, which runs after the handler returns`
			_, _ = w.WriteString(c.Path())
		})
	})
	app.Get("/helpers", func(c fiber.Ctx) error {
		remember(c.Get("X"))                       // want `c\.Get result outlives the request: passed to remember, where it is stored in package-level variable lastAgent`
		helpers.Remember(c.Get("X"))               // want `c\.Get result outlives the request: passed to helpers\.Remember, where it is stored in package-level variable last`
		helpers.Spawn(func() { _ = c.Path() })     // want `context c outlives the request: passed to helpers\.Spawn, where it is used by a goroutine that is never waited for`
		lastAgent = helpers.Trim(c.Get("X"))       // want `c\.Get result outlives the request`
		lastAgent = header(c)                      // want `header result outlives the request`
		helpers.Fill(&lastAgent, c.Query("q"))     // want `c\.Query result outlives the request: passed to helpers\.Fill, where it is stored in package-level variable lastAgent`
		holderBox = helpers.Wrap(c.Get("X"))       // want `c\.Get result outlives the request: stored in package-level variable holderBox`
		return nil
	})
	app.Get("/counter", counter())
	app.Get("/queue", queue(make(chan string)))
}

var holderBox *helpers.Box

func remember(s string) { lastAgent = s } // want remember:"param 0 stored in package-level variable lastAgent"

func header(c fiber.Ctx) string { return c.Get("X-Request-ID") } // want header:"result 0 <- param 0"

func process(string) {}

func work(context.Context) {}

// counter's handler writes a variable every request shares.
func counter() fiber.Handler {
	var last string
	return func(c fiber.Ctx) error {
		last = c.Path() // want `c\.Path result outlives the request: stored in last, declared outside the handler`
		return c.SendString(last)
	}
}

func queue(out chan string) fiber.Handler { // want queue:"result 0 <- param 0"
	return func(c fiber.Ctx) error {
		out <- c.Params("id") // want `c\.Params result outlives the request: sent on a channel in out, declared outside the handler`
		return nil
	}
}
