// Package safe uses request data in ways that end within the handler, or
// copies it first. The analyzer reports nothing here.
package safe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"

	"helpers"
)

var (
	lastAgent string
	lastBody  []byte
	method    string
	size      int
	app       *fiber.App
	hits      = map[string]int{}
	results   = make(chan int, 1)
)

func register(a *fiber.App) {
	a.Get("/copies", func(c fiber.Ctx) error {
		lastAgent = strings.Clone(c.Get("User-Agent"))
		lastAgent = string([]byte(c.Get("X")))
		lastAgent = helpers.Copy(c.Get("X"))
		lastAgent = fmt.Sprintf("%s", c.Path())
		lastAgent = c.Get("A") + c.Get("B")
		lastBody = bytes.Clone(c.Body())
		lastBody = []byte(c.Query("q"))
		hits[strings.Clone(c.Path())]++
		return nil
	})
	a.Get("/scalars", func(c fiber.Ctx) error {
		size = len(c.Body())
		n, err := strconv.Atoi(c.Query("n"))
		if err != nil {
			return err
		}
		size = n
		hits["static"] = fiber.Params[int](c, "page")
		return nil
	})
	a.Get("/app-lifetime", func(c fiber.Ctx) error {
		method = c.Method()
		app = c.App()
		lastAgent = c.App().Name()
		return nil
	})
	a.Get("/local", func(c fiber.Ctx) error {
		v := c.Get("X")
		parts := []string{v, c.Path()}
		seen := map[string]bool{}
		for _, p := range parts {
			seen[p] = true
		}
		set := func(s string) { v = s }
		set(c.Query("q"))
		c.Locals("agent", v)
		return c.SendString(v)
	})
	a.Get("/error", func(c fiber.Ctx) error {
		// The error handler runs before Fiber releases the context.
		return errors.New(c.Get("X"))
	})
	a.Get("/context", func(c fiber.Ctx) error {
		// c.Context() is the user context, which outlives the handler on purpose.
		go background(c.Context())
		return nil
	})
	a.Get("/waitgroup", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Path()
		}()
		wg.Wait()
		return nil
	})
	a.Get("/waitgroup-go", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Go(func() { _ = c.Path() })
		wg.Wait()
		return nil
	})
	a.Get("/channel", func(c fiber.Ctx) error {
		done := make(chan int)
		go func() { done <- len(c.Body()) }()
		return c.SendString(strconv.Itoa(<-done))
	})
	a.Get("/signal", func(c fiber.Ctx) error {
		go func() {
			results <- len(c.Path())
		}()
		return nil
	})
	a.Get("/abandon", func(c fiber.Ctx) error {
		cc, ok := c.(fiber.CustomCtx)
		if !ok {
			return nil
		}
		cc.Abandon()
		go func() { _ = cc.Path() }()
		return nil
	})
	a.Get("/fill", func(c fiber.Ctx) error {
		var local string
		helpers.Fill(&local, c.Get("X"))
		return c.SendString(local)
	})
	a.Get("/nested", func(c fiber.Ctx) error {
		var inner string
		next := func(c fiber.Ctx) error {
			inner = c.Get("X")
			return nil
		}
		if err := next(c); err != nil {
			return err
		}
		return c.SendString(inner)
	})
}

func background(context.Context) {}
