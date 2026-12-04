// Package fiber is the part of github.com/gofiber/fiber/v3 the tests use. The
// analyzer takes its getters from a table, so only their names and types
// matter here.
package fiber

import (
	"bufio"
	"context"

	"github.com/valyala/fasthttp"
)

type Handler = func(Ctx) error

type Ctx interface {
	context.Context
	App() *App
	Authorization() (scheme, credentials string)
	Bind() *Bind
	Body() []byte
	Context() context.Context
	Get(key string, defaultValue ...string) string
	Hijack(handler fasthttp.HijackHandler)
	Locals(key any, value ...any) any
	Method(override ...string) string
	Params(key string, defaultValue ...string) string
	Path(override ...string) string
	Query(key string, defaultValue ...string) string
	Request() *fasthttp.Request
	Res() Res
	SendStreamWriter(streamWriter func(*bufio.Writer)) error
	SendString(body string) error
	Status(status int) Ctx
}

type CustomCtx interface {
	Ctx
	Abandon()
}

type Res interface {
	Body() []byte
}

type Bind struct{}

func (b *Bind) All(out any) error { return nil }

func (b *Bind) Query(out any) error { return nil }

func (b *Bind) Form(out any) error { return nil }

func (b *Bind) WithoutAutoHandling() *Bind { return b }

type State struct{}

func (s *State) Set(key string, value any) {}

func (app *App) State() *State { return &State{} }

type App struct {
	name     string
	handlers []Handler
}

func (app *App) Get(path string, handlers ...Handler) {
	app.handlers = append(app.handlers, handlers...)
}

func (app *App) GetString(s string) string { return s }

func (app *App) Name() string { return app.name }

func Params[V string | int](c Ctx, key string, defaultValue ...V) V {
	var v V
	return v
}
