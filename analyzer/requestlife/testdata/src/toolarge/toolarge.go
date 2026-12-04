// Package toolarge runs with a zero work limit, so any function touching
// memory is too large.
package toolarge

import "github.com/gofiber/fiber/v3"

var kept string

func handle(c fiber.Ctx) error { // want `handle is too large for requestlife to check`
	var h struct{ agent string }
	h.agent = c.Get("X")
	kept = h.agent
	return nil
}
