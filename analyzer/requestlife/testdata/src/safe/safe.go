// Package safe uses request data in ways that end within the handler, or
// copies it first. The analyzer reports nothing here.
package safe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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
	inFlight  = map[string]fiber.Ctx{}
	stop      = make(chan struct{})
	mu        sync.Mutex
	db        = &store{}
	database  *store
	kept      fiber.Ctx
	ids       []int
	since     time.Time
)

type page struct {
	Since time.Time
	IDs   []int
	Page  int
}

func register(a *fiber.App) {
	a.Get("/copies", func(c fiber.Ctx) error {
		lastAgent = strings.Clone(c.Get("User-Agent"))
		lastAgent = string([]byte(c.Get("X")))
		lastAgent = helpers.Copy(c.Get("X"))
		lastAgent = fmt.Sprintf("%s", c.Path())
		lastAgent = "id=" + c.Get("A")
		lastAgent = c.Get("A") + "/" + c.Get("B")
		lastBody = bytes.Clone(c.Body())
		lastBody = []byte(c.Query("q"))
		lastBody = slices.Clone(c.Body())
		hits[strings.Clone(c.Path())]++
		return nil
	})
	a.Get("/method-value", func(c fiber.Ctx) error {
		conv := c.App().GetString
		lastAgent = conv("static")
		return nil
	})
	a.Get("/context-arg", func(c fiber.Ctx) error {
		// Ctx is never canceled, so no goroutine watches it.
		ctx, cancel := context.WithTimeout(c, time.Second)
		defer cancel()
		return ctx.Err()
	})
	a.Get("/detach", func(c fiber.Ctx) error {
		// The goroutine only clears the context it could reach.
		s := &session{c: c}
		go s.detach()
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
	a.Get("/in-flight-helper", func(c fiber.Ctx) error {
		id := c.Params("id")
		mu.Lock()
		inFlight[id] = c
		mu.Unlock()
		defer unregister(id)
		return nil
	})
	a.Get("/cancel-on-ctx", func(c fiber.Ctx) error {
		// A Fiber context is never done, so neither is ctx before cancel.
		ctx, cancel := context.WithCancel(c)
		go func() {
			defer cancel()
			_ = c.Path()
		}()
		<-ctx.Done()
		return nil
	})
	a.Get("/select-ctx-done", func(c fiber.Ctx) error {
		res := make(chan string, 1)
		go func() { res <- strings.Clone(c.Path()) }()
		select {
		case v := <-res:
			return c.SendString(v)
		case <-c.Done(): // never ready: Fiber's Done returns nil
			return nil
		}
	})
	a.Get("/cancel-join", func(c fiber.Ctx) error {
		// The handler returns once the goroutine has called cancel.
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			defer cancel()
			_ = c.Path()
		}()
		<-ctx.Done()
		return nil
	})
	a.Get("/channel", func(c fiber.Ctx) error {
		done := make(chan int)
		go func() { done <- len(c.Body()) }()
		return c.SendString(strconv.Itoa(<-done))
	})
	a.Get("/both", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		go func() { res <- len(c.Body()) }()
		go func() { res <- len(c.Path()) }()
		return c.SendString(strconv.Itoa(<-res + <-res))
	})
	a.Get("/length", func(c fiber.Ctx) error {
		ua := c.Get("User-Agent")
		go func() { ids = append(ids, len(ua)) }()
		return nil
	})
	a.Get("/in-flight", func(c fiber.Ctx) error {
		// The entry is deleted again before the handler returns.
		id := c.Params("id")
		mu.Lock()
		inFlight[id] = c
		mu.Unlock()
		defer func() {
			mu.Lock()
			delete(inFlight, id)
			mu.Unlock()
		}()
		seen := c.Get("X")
		hits[seen]++
		defer delete(hits, seen)
		return nil
	})
	a.Get("/group", func(c fiber.Ctx) error {
		g, _ := helpers.Group()
		g.Go(func() { _ = c.Path() })
		g.Wait()
		return nil
	})
	a.Get("/fan-out", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		for _, k := range []string{"a", "b"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = c.Get(k)
			}()
			wg.Go(func() { _ = c.Get(k) })
		}
		wg.Wait()
		return nil
	})
	a.Get("/deferred-wait", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() { _ = c.Path() })
		return nil
	})
	a.Get("/dto", func(c fiber.Ctx) error {
		// The methods run on values made for this request.
		f := &form{}
		if err := f.fill(c); err != nil {
			return err
		}
		var p parser = &helpers.Form{}
		return p.Parse(c)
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
	a.Get("/fields", func(c fiber.Ctx) error {
		// Only the field that holds request data carries it.
		s := &scope{c: c, db: db, name: "static"}
		database = s.db
		lastAgent = s.name
		go s.db.Flush()
		parts := []string{"static", c.Get("X")}
		lastAgent = parts[0]
		return nil
	})
	a.Get("/bound-numbers", func(c fiber.Ctx) error {
		var p page
		if err := c.Bind().Query(&p); err != nil {
			return err
		}
		size, ids, since = p.Page, p.IDs, p.Since
		return nil
	})
	a.Get("/handler-in-goroutine", func(c fiber.Ctx) error {
		go func() {
			app.Get("/later", func(c fiber.Ctx) error { return c.SendString(c.Get("X")) })
		}()
		return nil
	})
	a.Get("/unread", func(c fiber.Ctx) error {
		// The goroutines never read the request data they could reach.
		st := &state{name: c.Get("X")}
		go func() { st.count++ }()
		go ignore(c)
		go func() { ignore(c) }()
		return nil
	})
	a.Get("/per-request", func(c fiber.Ctx) error {
		// The handler, and the variable it writes, are built for this request.
		return perRequest()(c)
	})
	a.Get("/per-request-method", func(c fiber.Ctx) error {
		// The receiver is made for this request.
		return (&controller{}).show(c)
	})
	a.Get("/per-request-bound", func(c fiber.Ctx) error {
		return boundPerRequest()(c)
	})
	a.Get("/wait-all", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		wg.Go(func() { _ = c.Path() })
		if c.Query("fast") != "" {
			wg.Wait()
			return nil
		}
		wg.Wait()
		return nil
	})
	a.Get("/struct-fields", func(c fiber.Ctx) error {
		// Only the copied fields are kept.
		f := readFilter(c)
		hits[f.Status]++
		p := filter{Status: strings.Clone(c.Query("status")), Search: c.Query("q")}
		lastAgent = p.Status
		o := wrapper{F: readFilter(c)}
		lastAgent = o.F.Status
		n := wrapper{F: filter{Status: "static", Search: c.Query("q")}}
		lastAgent = n.F.Status
		return c.SendString(f.Search + p.Search)
	})
	a.Get("/start-wait", func(c fiber.Ctx) error {
		// When start fails, no goroutine is left running.
		var w worker
		if err := w.start(c.Path()); err != nil {
			return err
		}
		return w.Wait()
	})
	a.Get("/after-func-stop", func(c fiber.Ctx) error {
		t := time.AfterFunc(time.Second, func() { _ = c.Path() })
		defer t.Stop()
		return nil
	})
	a.Get("/abandon-helper", func(c fiber.Ctx) error {
		go func() { _ = c.Path() }()
		return handOver(c)
	})
	a.Get("/stop-helper", func(c fiber.Ctx) error {
		h := hold(c.Path())
		defer h.release()
		return nil
	})
	a.Get("/timeout-like", func(c fiber.Ctx) error {
		// Each branch either receives from the goroutine or hands c over.
		done := make(chan error, 1)
		go func() { done <- c.SendString(c.Path()) }()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Second):
			return handOver(c)
		}
	})
	a.Get("/fan-in", func(c fiber.Ctx) error {
		// One receive per goroutine, in a loop that could run zero times.
		hs := []string{"A", "B"}
		res := make(chan string, len(hs))
		for _, h := range hs {
			go func() { res <- strings.Clone(c.Get(h)) }()
		}
		var out []string
		for range hs {
			out = append(out, <-res)
		}
		return c.SendString(strings.Join(out, ","))
	})
	a.Get("/deferred-closure-wait", func(c fiber.Ctx) error {
		var wg sync.WaitGroup
		defer func() { wg.Wait() }()
		wg.Add(1)
		go func() { defer wg.Done(); _ = c.Path() }()
		return nil
	})
	a.Get("/watcher", func(c fiber.Ctx) error {
		// The goroutines only watch c for cancellation, as pgx does.
		go stopOn(c, stop)
		w := &watcher{unwatch: make(chan struct{})}
		w.watch(c)
		defer w.unwatchNow()
		return nil
	})
	a.Get("/fan-in-int", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		for range 2 {
			go func() { res <- len(c.Path()) }()
		}
		for range 2 {
			<-res
		}
		return nil
	})
	a.Get("/fan-in-classic", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		for i := 0; i < 2; i++ {
			go func() { res <- len(c.Path()) }()
		}
		for i := 0; i < 2; i++ {
			<-res
		}
		return nil
	})
	a.Get("/fan-in-map", func(c fiber.Ctx) error {
		res := make(chan int, 2)
		keys := map[string]bool{"a": true, "b": true}
		for k := range keys {
			go func() { res <- len(c.Get(k)) }()
		}
		for range keys {
			<-res
		}
		return nil
	})
	a.Get("/fan-in-one", func(c fiber.Ctx) error {
		res := make(chan int, 1)
		go func() { res <- len(c.Path()) }()
		for range 1 {
			<-res
		}
		return nil
	})
	a.Get("/first-of-one", func(c fiber.Ctx) error {
		res := make(chan string, 1)
		go func() { res <- strings.Clone(c.Path()) }()
		for range 2 {
			if v := <-res; v != "" {
				return c.SendString(v)
			}
		}
		return nil
	})
	a.Get("/fan-in-select", func(c fiber.Ctx) error {
		ca, cb := make(chan string, 1), make(chan string, 1)
		go func() { ca <- strings.Clone(c.Get("A")) }()
		go func() { cb <- strings.Clone(c.Get("B")) }()
		var x, y string
		for range 2 {
			select {
			case x = <-ca:
			case y = <-cb:
			}
		}
		return c.SendString(x + y)
	})
	a.Get("/fan-in-closed", func(c fiber.Ctx) error {
		res := make(chan int)
		var wg sync.WaitGroup
		for _, k := range []string{"a", "b"} {
			wg.Go(func() { res <- len(c.Get(k)) })
		}
		go func() { wg.Wait(); close(res) }()
		n := 0
		for r := range res {
			n += r
		}
		return c.SendString(strconv.Itoa(n))
	})
	a.Get("/own-ctx", func(c fiber.Ctx) error {
		// A context built by hand is not one Fiber pools.
		kept = &custom{}
		return nil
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

func background(context.Context) {} // want background:"never reads param 0"

type store struct{}

func (*store) Flush() {}

type scope struct {
	c    fiber.Ctx
	db   *store
	name string
}

type state struct {
	name  string
	count int
}

func ignore(fiber.Ctx) {} // want ignore:"never reads param 0"

type form struct{ name string }

type parser interface{ Parse(c fiber.Ctx) error }

func (f *form) fill(c fiber.Ctx) error { // want fill:"param 1 -> param 0.0; never reads param 0"
	f.name = c.Params("name")
	return nil
}

func perRequest() fiber.Handler {
	var seen string
	return func(c fiber.Ctx) error {
		seen = c.Get("X")
		return c.SendString(seen)
	}
}

// session holds the context of its request until detach clears it.
type session struct {
	c  fiber.Ctx
	mu sync.Mutex
}

func (s *session) detach() { // want detach:"never reads param 0"
	s.mu.Lock()
	s.c = nil
	s.mu.Unlock()
}

// custom implements fiber.Ctx without coming from Fiber's pool.
type custom struct{ fiber.Ctx }

type controller struct{ last string }

func (h *controller) show(c fiber.Ctx) error { // want show:"param 1 -> param 0.0"
	h.last = c.Params("id")
	return c.SendString(h.last)
}

// boundPerRequest binds a handler to a receiver it makes for each call.
func boundPerRequest() fiber.Handler {
	return (&controller{}).show
}

type filter struct{ Status, Search string }

type wrapper struct {
	F   filter
	Tag string
}

func readFilter(c fiber.Ctx) filter { // want readFilter:"result 0 <- param 0"
	return filter{Status: strings.Clone(c.Query("status")), Search: c.Query("q")}
}

type worker struct {
	wg  sync.WaitGroup
	out string
}

func (w *worker) start(s string) error { // want start:"param 1 read by a goroutine that is never waited for"
	if s == "" {
		return errors.New("empty")
	}
	w.wg.Go(func() { w.out = strings.ToUpper(s) })
	return nil
}

func (w *worker) Wait() error { // want Wait:"waits on param 0; never reads param 0"
	w.wg.Wait()
	return nil
}

func handOver(c fiber.Ctx) error { // want handOver:"waits on param 0"
	if cc, ok := c.(fiber.CustomCtx); ok {
		cc.Abandon()
	}
	return nil
}

// holder runs expire unless release stops it first, as the proxy's upload
// bound does.
type holder struct {
	path string
	t    *time.Timer
}

func hold(path string) *holder { // want hold:"result 0 holds param 0; param 0 read by the time.AfterFunc callback, which runs after the handler returns"
	h := &holder{path: path}
	h.t = time.AfterFunc(time.Second, h.expire)
	return h
}

func (h *holder) expire() { fmt.Println(h.path) }

func (h *holder) release() { h.t.Stop() } // want release:"waits on param 0"

func stopOn(ctx context.Context, stop chan struct{}) { // want stopOn:"never reads param 0"
	select {
	case <-ctx.Done():
	case <-stop:
	}
}

// watcher is pgx's ctxwatch.ContextWatcher in short.
type watcher struct {
	unwatch  chan struct{}
	canceled bool
}

func (w *watcher) watch(ctx context.Context) {
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				w.canceled = ctx.Err() != nil
				<-w.unwatch
			case <-w.unwatch:
			}
		}()
	}
}

func (w *watcher) unwatchNow() { w.unwatch <- struct{}{} }

// unregister deletes the entry a handler added to inFlight.
func unregister(id string) {
	mu.Lock()
	delete(inFlight, id)
	mu.Unlock()
}
