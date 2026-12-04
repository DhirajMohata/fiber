// Package fiber is the part of github.com/gofiber/fiber/v3 the tests use. The
// analyzer only looks at the types and method names, never at these bodies.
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
	Body() []byte
	Context() context.Context
	Get(key string, defaultValue ...string) string
	Locals(key any, value ...any) any
	Method(override ...string) string
	Next() error
	Params(key string, defaultValue ...string) string
	Path(override ...string) string
	Query(key string, defaultValue ...string) string
	Req() Req
	Request() *fasthttp.Request
	RequestCtx() *fasthttp.RequestCtx
	Res() Res
	SendStreamWriter(streamWriter func(*bufio.Writer)) error
	SendString(body string) error
	Status(status int) Ctx
}

type CustomCtx interface {
	Ctx
	Abandon()
}

type Req interface {
	Body() []byte
	Get(key string, defaultValue ...string) string
}

type Res interface {
	Body() []byte
	Get(key string, defaultValue ...string) string
}

type App struct{ name string }

func New() *App { return &App{} }

func (app *App) Get(path string, handlers ...Handler) {}

func (app *App) GetString(s string) string { return s }

func (app *App) Name() string { return app.name }

func Params[V string | int](c Ctx, key string, defaultValue ...V) V {
	var v V
	return v
}
