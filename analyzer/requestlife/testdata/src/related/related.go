// Package related has a leak for each kind of source, so Test_Related can
// check where the related information of each diagnostic points.
package related

import (
	"helpers"

	"github.com/gofiber/fiber/v3"
)

var (
	kept  string
	ctxs  []fiber.Ctx
	query struct{ Name string }
)

func register(app *fiber.App) {
	app.Get("/result", func(c fiber.Ctx) error {
		kept = c.Get("X") // want `c\.Get result outlives the request: stored in package-level variable kept`
		return nil
	})
	app.Get("/context", func(c fiber.Ctx) error {
		ctxs = append(ctxs, c) // want `context c outlives the request: stored in package-level variable ctxs`
		return nil
	})
	app.Get("/bound", func(c fiber.Ctx) error {
		return c.Bind().Query(&query) // want `data bound by c\.Bind\(\)\.Query outlives the request: stored in package-level variable query`
	})
	app.Get("/helper", func(c fiber.Ctx) error {
		kept = helpers.Agent(c) // want `helpers\.Agent result outlives the request: stored in package-level variable kept`
		return nil
	})
	app.Get("/via", func(c fiber.Ctx) error {
		helpers.Spawn(func() { _ = c.Path() }) // want `data from context c outlives the request: passed to helpers\.Spawn, where it is read by a goroutine that is never waited for`
		return nil
	})
	shared := &helpers.Controller{}
	app.Get("/handler", shared.Show) // want `data from the context of handler helpers\.Controller\.Show outlives the request: stored in its receiver, which every request shares`
}
