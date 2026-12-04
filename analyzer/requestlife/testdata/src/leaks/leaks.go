// Package leaks keeps request data past the handler in every way the
// analyzer reports.
package leaks

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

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
	queued    []string
	jobs      = make(chan []byte, 8)
	finished  = make(chan int, 1)
	wrapped   []*wrapper
	names     = make(chan string, 8)
	cfg       struct{ last string }
	holder    *state
	holderBox *helpers.Box
	lastQuery query
	headers   map[string]string
)

type state struct{ c fiber.Ctx }

type query struct{ Name string }

type request struct{ name string }

func (r *request) run() { process(r.name) }

func (r *request) write(w *bufio.Writer) { _, _ = w.WriteString(r.name) }

// wrapper keeps the context of its request.
type wrapper struct{ c fiber.Ctx }

func wrap(c fiber.Ctx) *wrapper { return &wrapper{c: c} } // want wrap:"result 0 holds param 0"

func (w *wrapper) agent() string { return w.c.Get("User-Agent") } // want agent:"result 0 <- param 0"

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
		lastAgent = strings.TrimSpace(c.Get("X"))     // want `c\.Get result outlives the request`
		lastErr = errors.New(c.Query("reason"))       // want `c\.Query result outlives the request: stored in package-level variable lastErr`
		lastAgent = strings.ToUpper(c.Get("X-Upper")) // want `c\.Get result outlives the request`
		lastAgent, _, _ = strings.Cut(c.Path(), "/")  // want `c\.Path result outlives the request`
		return nil
	})
	app.Get("/closure", func(c fiber.Ctx) error {
		hook = func() { _ = c.Path() } // want `context c outlives the request: stored in package-level variable hook`
		return nil
	})
	app.Get("/go", func(c fiber.Ctx) error {
		go func() { // want `context c outlives the request: read by a goroutine that is never waited for`
			_ = c.Path()
		}()
		go process(c.Get("X")) // want `c\.Get result outlives the request: read by a goroutine that is never waited for`
		go work(c)             // want `context c outlives the request: read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/stream", func(c fiber.Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) { // want `context c outlives the request: read by the SendStreamWriter callback, which runs after the handler returns`
			_, _ = w.WriteString(c.Path())
		})
	})
	app.Get("/helpers", func(c fiber.Ctx) error {
		remember(c.Get("X"))                   // want `c\.Get result outlives the request: passed to remember, where it is stored in package-level variable lastAgent`
		helpers.Remember(c.Get("X"))           // want `c\.Get result outlives the request: passed to helpers\.Remember, where it is stored in package-level variable last`
		helpers.Spawn(func() { _ = c.Path() }) // want `data from context c outlives the request: passed to helpers\.Spawn, where it is read by a goroutine that is never waited for`
		lastAgent = helpers.Trim(c.Get("X"))   // want `c\.Get result outlives the request`
		lastAgent = header(c)                  // want `header result outlives the request`
		helpers.Fill(&lastAgent, c.Query("q")) // want `c\.Query result outlives the request: passed to helpers\.Fill, where it is stored in package-level variable lastAgent`
		holderBox = helpers.Wrap(c.Get("X"))   // want `c\.Get result outlives the request: stored in package-level variable holderBox`
		lastAgent = helpers.Agent(c)           // want `helpers\.Agent result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/bind", func(c fiber.Ctx) error {
		var q query
		if err := c.Bind().Query(&q); err != nil {
			return err
		}
		lastAgent = q.Name // want `data bound by c\.Bind\(\)\.Query outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/hijack", func(c fiber.Ctx) error {
		c.Hijack(func(conn net.Conn) { // want `context c outlives the request: read by the Hijack callback, which runs after the handler returns`
			_, _ = conn.Write([]byte(c.Path()))
		})
		return nil
	})
	app.Get("/struct", func(c fiber.Ctx) error {
		st := &request{name: c.Get("X")}
		go func() { // want `c\.Get result outlives the request: read by a goroutine that is never waited for`
			process(st.name)
		}()
		return nil
	})
	app.Get("/slice", func(c fiber.Ctx) error {
		parts := []string{"static", c.Get("X")}
		lastAgent = parts[1] // want `c\.Get result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/status", func(c fiber.Ctx) error {
		lastCtx = c.Status(200) // want `context c outlives the request: stored in package-level variable lastCtx`
		return nil
	})
	app.Get("/insert", func(c fiber.Ctx) error {
		queued = slices.Insert(queued, 0, c.Get("X")) // want `c\.Get result outlives the request: passed to slices\.Insert, where it is stored in package-level variable queued`
		return nil
	})
	app.Get("/helper-send", func(c fiber.Ctx) error {
		send(names, c.Get("X")) // want `c\.Get result outlives the request: passed to send, where it is sent on a channel in package-level variable names`
		return nil
	})
	app.Get("/joined-store", func(c fiber.Ctx) error {
		// Waiting covers the goroutine spawnAndKeep starts, not what it stores.
		done := make(chan int)
		spawnAndKeep(c.Get("X"), done) // want `c\.Get result outlives the request: passed to spawnAndKeep, where it is stored in package-level variable lastAgent`
		<-done
		return nil
	})
	app.Get("/goroutine-print", func(c fiber.Ctx) error {
		go func() { fmt.Println(c.Params("id")) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/waitgroup-go", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Go(func() { _ = c.Path() }) // want `context c outlives the request: passed to wg\.Go, where it is read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/pointer", func(c fiber.Ctx) error {
		job := &request{name: c.Params("id")}
		go job.run() // want `c\.Params result outlives the request: read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/stream-method", func(c fiber.Ctx) error {
		job := &request{name: c.Params("id")}
		return c.SendStreamWriter(job.write) // want `c\.Params result outlives the request: read by the SendStreamWriter callback, which runs after the handler returns`
	})
	app.Get("/bind-all", func(c fiber.Ctx) error {
		var q query
		if err := c.Bind().All(&q); err != nil {
			return err
		}
		lastAgent = q.Name // want `data bound by c\.Bind\(\)\.All outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/wrapped", func(c fiber.Ctx) error {
		w := &wrapper{c: c}
		lastAgent = w.agent() // want `w\.agent result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/min", func(c fiber.Ctx) error {
		lastAgent = min(c.Get("A"), c.Get("B")) // want `c\.Get result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/shared-copy", func(c fiber.Ctx) error {
		// queued holds what /insert stored, which is reported there.
		queued = append(queued, strings.Clone(c.Get("X")))
		return nil
	})
	app.Get("/goroutine-bytes", func(c fiber.Ctx) error {
		go isJSON(c.Body())        // want `c\.Body result outlives the request: read by a goroutine that is never waited for`
		go isHTML(c.Get("Accept")) // want `c\.Get result outlives the request: read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/select-send", func(c fiber.Ctx) error {
		select { // want `c\.Get result outlives the request: sent on a channel in package-level variable names`
		case names <- c.Get("X"):
		default:
		}
		return nil
	})
	app.Get("/tail", func(c fiber.Ctx) error {
		parts := []string{"static", c.Get("X")}
		tail := parts[1:]
		lastAgent = tail[:1][0] // want `c\.Get result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/other-package", func(c fiber.Ctx) error {
		helpers.Kept = c.Get("X") // want `c\.Get result outlives the request: stored in package-level variable helpers\.Kept`
		return nil
	})
	app.Get("/bind-global", func(c fiber.Ctx) error {
		return c.Bind().Query(&lastQuery) // want `data bound by c\.Bind\(\)\.Query outlives the request: stored in package-level variable lastQuery`
	})
	app.Get("/maps-clone", func(c fiber.Ctx) error {
		headers = maps.Clone(map[string]string{"ua": c.Get("User-Agent")}) // want `c\.Get result outlives the request: stored in package-level variable headers`
		return nil
	})
	app.Get("/app-state", func(c fiber.Ctx) error {
		c.App().State().Set("last", c.Get("X")) // want `c\.Get result outlives the request: stored in the app's State, which every request shares`
		return nil
	})
	app.Get("/bind-chained", func(c fiber.Ctx) error {
		return c.Bind().WithoutAutoHandling().Query(&lastQuery) // want `data bound by c\.Bind\(\)\.WithoutAutoHandling\(\)\.Query outlives the request: stored in package-level variable lastQuery`
	})
	app.Get("/bind-form", func(c fiber.Ctx) error {
		return c.Bind().Form(&lastQuery) // want `data bound by c\.Bind\(\)\.Form outlives the request: stored in package-level variable lastQuery`
	})
	app.Get("/copy", func(c fiber.Ctx) error {
		copy(paths, []string{c.Path()}) // want `c\.Path result outlives the request: stored in package-level variable paths`
		return nil
	})
	app.Get("/signal", func(c fiber.Ctx) error {
		go func() { // want `context c outlives the request: read by a goroutine that is never waited for`
			finished <- len(c.Path())
		}()
		return nil
	})
	app.Get("/deferred-signal", func(c fiber.Ctx) error {
		go func() { // want `context c outlives the request: read by a goroutine that is never waited for`
			defer func() { finished <- 1 }()
			_ = c.Path()
		}()
		return nil
	})
	app.Get("/no-wait", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Add(1)
		go helpers.Work(&wg, c.Path()) // want `c\.Path result outlives the request: read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/other-wait", func(c fiber.Ctx) error {
		var wg, other sync.WaitGroup
		wg.Add(1)
		go func() { // want `context c outlives the request: read by a goroutine that is never waited for`
			defer wg.Done()
			_ = c.Get("X")
		}()
		other.Wait()
		return nil
	})
	app.Get("/wait-in-loop", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Wait()
			if i == 1 {
				wg.Go(func() { _ = c.Path() }) // want `passed to wg\.Go, where it is read by a goroutine that is never waited for`
			}
		}
		return nil
	})
	app.Get("/select-timeout", func(c fiber.Ctx) error {
		done := make(chan int)
		go func() { done <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		return nil
	})
	app.Get("/select-ctx-timeout", func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		done := make(chan int, 1)
		go func() { done <- len(c.Path()) + len(fmt.Sprint(ctx)) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		select {
		case <-done:
		case <-ctx.Done():
		}
		return nil
	})
	app.Get("/cancel-or-deadline", func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		go func() { // want `context c outlives the request: read by a goroutine that is never waited for`
			defer cancel()
			_ = c.Path()
		}()
		<-ctx.Done()
		return nil
	})
	app.Get("/not-a-barrier", func(c fiber.Ctx) error {
		t := &throttle{}
		go func() { t.use(); _ = c.Path() }() // want `context c outlives the request: read by a goroutine that is never waited for`
		t.Wait()
		return nil
	})
	app.Get("/collect-or-timeout", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		for range 2 {
			go func() { res <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		}
		for range 2 {
			select {
			case <-res:
			case <-time.After(time.Second):
			}
		}
		return nil
	})
	app.Get("/first-wins", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		go func() { res <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		go func() { res <- len(c.Path()) }()
		finished <- <-res
		return nil
	})
	app.Get("/select-default", func(c fiber.Ctx) error {
		done := make(chan int)
		go func() { done <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		select {
		case <-done:
		default:
		}
		return nil
	})
	app.Get("/wait-maybe", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Go(func() { _ = c.Path() }) // want `passed to wg\.Go, where it is read by a goroutine that is never waited for`
		if c.Query("sync") != "" {
			wg.Wait()
		}
		return nil
	})
	app.Get("/early-return", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Go(func() { _ = c.Path() }) // want `passed to wg\.Go, where it is read by a goroutine that is never waited for`
		if c.Query("fast") != "" {
			return nil
		}
		wg.Wait()
		return nil
	})
	app.Get("/struct-field", func(c fiber.Ctx) error {
		f := readFilter(c)
		lastAgent = f.Search // want `readFilter result outlives the request: stored in package-level variable lastAgent`
		p := filter{Status: strings.Clone(c.Query("status")), Search: c.Query("q")}
		lastAgent = p.Search // want `c\.Query result outlives the request: stored in package-level variable lastAgent`
		o := struct{ F filter }{F: readFilter(c)}
		lastAgent = o.F.Search // want `readFilter result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/after-func", func(c fiber.Ctx) error {
		time.AfterFunc(time.Second, func() { _ = c.Path() }) // want `context c outlives the request: read by the time\.AfterFunc callback, which runs after the handler returns`
		return nil
	})
	app.Get("/first-answer", func(c fiber.Ctx) error {
		res := make(chan string, 2)
		for _, k := range []string{"a", "b"} {
			go func() { res <- strings.Clone(c.Get(k)) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		}
		for range 2 {
			if v := <-res; v != "" {
				return c.SendString(v)
			}
		}
		return nil
	})
	app.Get("/cancel-on-user-context", func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(c.Context()) // its deadline can end ctx first
		go func() { defer cancel(); _ = c.Path() }()   // want `context c outlives the request: read by a goroutine that is never waited for`
		<-ctx.Done()
		return nil
	})
	app.Get("/queue", func(c fiber.Ctx) error {
		helpers.Default.Push(c.Path()) // want `c\.Path result outlives the request: passed to helpers\.Default\.Push, where it is sent on a channel in package-level variable helpers\.Default`
		return nil
	})
	app.Get("/concat", func(c fiber.Ctx) error {
		lastAgent = c.Get("A") + c.Get("B") // want `c\.Get result outlives the request: stored in package-level variable lastAgent`
		return nil
	})
	app.Get("/first-error-break", func(c fiber.Ctx) error {
		errs := make(chan error, 3)
		for range 3 {
			go func() { errs <- c.Bind().Query(&struct{}{}) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		}
		var first error
		for range 3 {
			if err := <-errs; err != nil {
				first = err
				break
			}
		}
		return first
	})
	app.Get("/goto-out", func(c fiber.Ctx) error {
		res := make(chan int, 3)
		for range 3 {
			go func() { res <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		}
		for i := 0; i < 3; i++ {
			if <-res == 0 {
				goto out
			}
		}
	out:
		return nil
	})
	app.Get("/drain-until-canceled", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		for range 2 {
			go func() { res <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		}
		for c.Context().Err() == nil {
			<-res
		}
		return nil
	})
	app.Get("/forget-other", func(c fiber.Ctx) error {
		hits[c.Path()]++ // want `c\.Path result outlives the request: stored in package-level variable hits`
		defer forget("total")
		return nil
	})
	app.Get("/one-of-many", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		for range 2 {
			go func() { res <- len(c.Path()) }() // want `context c outlives the request: read by a goroutine that is never waited for`
		}
		<-res
		return nil
	})
	app.Get("/clone-in-place", func(c fiber.Ctx) error {
		// Write order isn't tracked, so the copy doesn't undo what Bind wrote.
		var q query
		if err := c.Bind().Query(&q); err != nil {
			return err
		}
		q.Name = strings.Clone(q.Name)
		lastQuery = q // want `data bound by c\.Bind\(\)\.Query outlives the request: stored in package-level variable lastQuery`
		return nil
	})
	app.Get("/other-delete", func(c fiber.Ctx) error {
		hits[c.Path()]++ // want `c\.Path result outlives the request: stored in package-level variable hits`
		defer delete(hits, c.Get("X"))
		return nil
	})
	app.Get("/other-abandon", func(c fiber.Ctx) error {
		var j job
		j.Abandon()
		go func() { _ = c.Path() }() // want `context c outlives the request: read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/context-goroutine", func(c fiber.Ctx) error {
		watch(c) // want `data from context c outlives the request: passed to watch, where it is read by a goroutine that is never waited for`
		return nil
	})
	app.Get("/constructor", func(c fiber.Ctx) error {
		wrapped = append(wrapped, wrap(c)) // want `wrap result outlives the request: stored in package-level variable wrapped`
		return nil
	})
	app.Get("/controller", (&controller{cache: map[string]string{}}).show)
	app.Get("/typed", (&typed[int]{}).show)
	app.Get("/remote-controller", (&helpers.Controller{}).Show) // want `data from the context of handler helpers\.Controller\.Show outlives the request: stored in its receiver, which every request shares`
	app.Get("/counter", counter())
	app.Get("/queue", queue(make(chan string)))
	app.Get("/relay", relay())
}

func remember(s string) { lastAgent = s } // want remember:"param 0 stored in package-level variable lastAgent"

func header(c fiber.Ctx) string { return c.Get("X-Request-ID") } // want header:"result 0 <- param 0"

func process(s string) { println(s) }

func isJSON(b []byte) bool { return b[0] == '{' }

func isHTML(s string) bool { return s[0] == '<' }

func send(ch chan string, s string) { ch <- s } // want send:"param 1 -> param 0\\[\\*\\]"

// spawnAndKeep both hands s to a goroutine and keeps it.
func spawnAndKeep(s string, done chan int) { // want spawnAndKeep:"param 0 read by a goroutine that is never waited for; param 0 stored in package-level variable lastAgent"
	go func() {
		process(s)
		done <- 1
	}()
	lastAgent = s
}

func work(ctx context.Context) { _ = ctx.Value("user") }

func watch(ctx context.Context) { // want watch:"param 0 read by a goroutine that is never waited for"
	go func() { _ = ctx.Value("user") }()
}

type job struct{}

func (job) Abandon() {}

// controller's handler is a method value, so every request shares its fields.
type controller struct {
	cache map[string]string
	last  string
}

func (h *controller) show(c fiber.Ctx) error { // want show:"param 1 -> param 0\\.0\\*; param 1 -> param 0\\.1"
	h.cache[c.Params("id")] = "x" // want `c\.Params result outlives the request: stored in receiver h, which every request shares`
	h.last = c.Get("X")           // want `c\.Get result outlives the request: stored in receiver h, which every request shares`
	return nil
}

// typed is a generic controller: the method value binds an instance that
// shares the generic method's body.
type typed[T any] struct{ last string }

func (h *typed[T]) show(c fiber.Ctx) error { // want show:"param 1 -> param 0\\.0"
	h.last = c.Get("X") // want `c\.Get result outlives the request: stored in receiver h, which every request shares`
	return nil
}

// counter's handler writes a variable every request shares.
func counter() fiber.Handler {
	var last string
	return func(c fiber.Ctx) error {
		last = c.Path() // want `c\.Path result outlives the request: stored in last, declared outside the handler`
		return c.SendString(last)
	}
}

func queue(out chan string) fiber.Handler { // want queue:"result 0 holds param 0"
	return func(c fiber.Ctx) error {
		out <- c.Params("id") // want `c\.Params result outlives the request: sent on a channel in out, declared outside the handler`
		return nil
	}
}

// relay's handler writes into objects every request shares.
func relay() fiber.Handler {
	out := make(chan string, 1)
	seen := &request{}
	byName := map[string]int{}
	recent := make([]string, 1)
	buf := make([]string, cap(out))
	cache := struct{ m map[string]string }{m: map[string]string{}}
	return func(c fiber.Ctx) error {
		out <- c.Get("X")       // want `c\.Get result outlives the request: sent on a channel in out, declared outside the handler`
		seen.name = c.Path()    // want `c\.Path result outlives the request: stored in seen, declared outside the handler`
		byName[c.Path()]++      // want `c\.Path result outlives the request: stored in byName, declared outside the handler`
		recent[0] = c.Path()    // want `c\.Path result outlives the request: stored in recent, declared outside the handler`
		buf[0] = c.Path()       // want `c\.Path result outlives the request: stored in buf, declared outside the handler`
		cache.m["k"] = c.Path() // want `c\.Path result outlives the request: stored in a value created outside the handler`
		return nil
	}
}

type filter struct{ Status, Search string }

func readFilter(c fiber.Ctx) filter { // want readFilter:"result 0 <- param 0"
	return filter{Status: strings.Clone(c.Query("status")), Search: c.Query("q")}
}

// forget deletes a key from hits, but not the one a handler added.
func forget(key string) { delete(hits, key) }

// throttle's Wait is only named like a barrier: it waits for nothing.
type throttle struct{ n int }

func (t *throttle) use() { t.n++ }

func (*throttle) Wait() {}

// Sibling handlers appending to one slice each get their own report.
func siblings(app *fiber.App) {
	app.Get("/a", func(c fiber.Ctx) error { queued = append(queued, c.Path()); return nil })   // want `c\.Path result outlives the request: stored in package-level variable queued`
	app.Get("/b", func(c fiber.Ctx) error { queued = append(queued, c.Get("X")); return nil }) // want `c\.Get result outlives the request: stored in package-level variable queued`
}

// startLookup returns the channel its goroutine answers on, so callers decide.
func startLookup(c fiber.Ctx) <-chan string { // want startLookup:"param 0 read by a goroutine that is never waited for"
	ch := make(chan string, 1)
	go func() { ch <- strings.Clone(c.Path()) }()
	return ch
}

func lookups(app *fiber.App) {
	app.Get("/waits", func(c fiber.Ctx) error { return c.SendString(<-startLookup(c)) })
	app.Get("/drops", func(c fiber.Ctx) error {
		startLookup(c) // want `data from context c outlives the request: passed to startLookup, where it is read by a goroutine that is never waited for`
		return nil
	})
}
