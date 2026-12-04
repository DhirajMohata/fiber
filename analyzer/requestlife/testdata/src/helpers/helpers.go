// Package helpers is called from the handlers in package leaks, so what its
// functions do reaches them through facts.
package helpers

import (
	"sync"

	"github.com/gofiber/fiber/v3"
)

var (
	last string
	Kept string
)

func Remember(s string) { last = s } // want Remember:"param 0 stored in package-level variable last"

// Form is filled from the request in each handler that needs one.
type Form struct{ Name string }

func (f *Form) Parse(c fiber.Ctx) error { // want Parse:"param 1 -> param 0.0"
	f.Name = c.Query("name")
	return nil
}

// Controller's handler is registered as a method value in package leaks.
type Controller struct{ last string }

func (h *Controller) Show(c fiber.Ctx) error { // want Show:"param 1 -> param 0.0"
	h.last = c.Get("X")
	return nil
}

// Group returns a WaitGroup the caller did not allocate, as errgroup.WithContext
// does.
func Group() (*sync.WaitGroup, error) { return new(sync.WaitGroup), nil }

func Agent(c fiber.Ctx) string { return c.Get("User-Agent") } // want Agent:"result 0 <- param 0"

func Spawn(f func()) { go f() } // want Spawn:"param 0 read by a goroutine that is never waited for"

func Trim(s string) string { // want Trim:"result 0 <- param 0"
	for len(s) > 0 && s[0] == ' ' {
		s = s[1:]
	}
	return s
}

func Work(wg *sync.WaitGroup, s string) {
	defer wg.Done()
	println(s)
}

func Copy(s string) string { return string([]byte(s)) }

type Box struct{ v string }

func Wrap(s string) *Box { return &Box{v: s} } // want Wrap:"result 0 holds param 0"

func Fill(dst *string, s string) { *dst = s } // want Fill:"param 1 -> param 0"

// Queue sends what it is given to a worker.
type Queue struct{ ch chan string }

func (q *Queue) Push(s string) { q.ch <- s } // want Push:"param 1 -> param 0.0*"

// Default is a package-level queue.
var Default = &Queue{ch: make(chan string, 1)}
