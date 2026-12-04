// Package toolarge is checked with a work limit of zero, so every function
// that looks at memory is too large to follow.
package toolarge

import "github.com/gofiber/fiber/v3"

var kept string

func handle(c fiber.Ctx) error { // want `handle is too large for requestlife to check`
	var h struct{ agent string }
	h.agent = c.Get("X")
	kept = h.agent
	return nil
}
