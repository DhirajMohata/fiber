// Package immutable is checked with -immutable: getters return copies, so
// only the context and the objects it hands out are request-owned.
package immutable

import (
	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

var (
	lastAgent string
	lastCtx   fiber.Ctx
	lastReq   *fasthttp.Request
)

func register(app *fiber.App) {
	app.Get("/", func(c fiber.Ctx) error {
		lastAgent = c.Get("User-Agent")
		lastAgent = c.App().GetString(c.Path())
		lastAgent = fiber.Params[string](c, "id")
		lastReq = c.Request() // want `c\.Request result outlives the request: stored in package-level variable lastReq`
		lastCtx = c           // want `context c outlives the request: stored in package-level variable lastCtx`
		return nil
	})
}
