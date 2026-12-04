// Package immutable is checked with -immutable: getters return copies, so
// only the context and the objects it hands out are request-owned.
package immutable

import (
	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

var (
	lastAgent string
	lastBody  []byte
	lastCtx   fiber.Ctx
	lastReq   *fasthttp.Request
)

type query struct{ Name string }

func register(app *fiber.App) {
	app.Get("/", func(c fiber.Ctx) error {
		lastAgent = c.Get("User-Agent")
		lastAgent = c.App().GetString(c.Path())
		lastAgent = fiber.Params[string](c, "id")
		lastReq = c.Request()     // want `c\.Request result outlives the request: stored in package-level variable lastReq`
		lastCtx = c               // want `context c outlives the request: stored in package-level variable lastCtx`
		lastBody = c.Res().Body() // want `c\.Res\(\)\.Body result outlives the request: stored in package-level variable lastBody`
		return nil
	})
	app.Get("/bind", func(c fiber.Ctx) error {
		// Bind writes query strings without copying, whatever the config.
		var q query
		if err := c.Bind().Query(&q); err != nil {
			return err
		}
		lastAgent = q.Name // want `data bound by c\.Bind\(\)\.Query outlives the request: stored in package-level variable lastAgent`
		return nil
	})
}
