// Package realfiber is checked against the real Fiber module, where the other
// cases use stubs.
package realfiber

import (
	"bufio"
	"context"
	"maps"
	"mime/multipart"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/client"
)

var (
	lastAgent   string
	lastFile    *multipart.FileHeader
	lastQueries map[string]string
	lastQuery   struct {
		Name string `query:"name"`
	}
)

type controller struct{ seen map[string]bool }

func (h *controller) show(c fiber.Ctx) error {
	h.seen[c.Params("id")] = true
	return nil
}

func Register(app *fiber.App) {
	app.Get("/agent", func(c fiber.Ctx) error {
		lastAgent = c.Get(fiber.HeaderUserAgent)
		return nil
	})
	app.Get("/bind", func(c fiber.Ctx) error {
		return c.Bind().Query(&lastQuery)
	})
	app.Get("/goroutine", func(c fiber.Ctx) error {
		go func() { _ = c.Path() }()
		return nil
	})
	app.Get("/show", (&controller{seen: map[string]bool{}}).show)
	app.Get("/safe", func(c fiber.Ctx) error {
		lastAgent = strings.Clone(c.Get("X"))
		ctx, cancel := context.WithTimeout(c, time.Second)
		defer cancel()
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() { _ = c.Path() })
		return ctx.Err()
	})
	app.Get("/stream", func(c fiber.Ctx) error {
		c.RequestCtx().SetBodyStreamWriter(func(w *bufio.Writer) {
			_, _ = w.WriteString(c.Query("topic"))
		})
		return nil
	})
	app.Post("/upload", func(c fiber.Ctx) error {
		fh, err := c.FormFile("file")
		if err != nil {
			return err
		}
		lastAgent = fh.Filename // a copy made while parsing the form
		lastFile = fh
		return nil
	})
	app.Post("/body", func(c fiber.Ctx) error {
		var body struct{ Name string }
		if err := c.Bind().Body(&body); err != nil {
			return err
		}
		lastAgent = body.Name // decoded into new strings, unless it is a form
		return nil
	})
	app.Get("/client", func(c fiber.Ctx) error {
		// The client copies the request before its goroutine starts.
		resp, err := client.Get("http://upstream/", client.Config{Ctx: c, Header: map[string]string{"X-Id": c.Get("X-Id")}})
		if err != nil {
			return err
		}
		defer resp.Close()
		return c.SendStatus(resp.StatusCode())
	})
	app.Get("/state", func(c fiber.Ctx) error {
		c.App().State().Set("agent", c.Get(fiber.HeaderUserAgent))
		lastQueries = maps.Clone(c.Queries()) // clone is linked from the runtime
		return nil
	})
}
