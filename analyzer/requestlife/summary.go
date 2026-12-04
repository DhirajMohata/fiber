package requestlife

import (
	"fmt"
	"iter"
	"math/bits"
	"slices"
	"strings"
)

// summary is what a function does with the data its callers pass in. It is
// exported as an object fact, so calls into other packages are judged by the
// callee's body: strings.Clone has no Returns edge, strings.TrimSpace has one.
type summary struct {
	// Returns[i] has bit j set when result i may hold data from parameter j.
	Returns []params
	// Fields[i][k], when present, has bit j set when field k of the struct
	// result i may hold data from parameter j.
	Fields [][]params
	// Holds[i] has bit j set when result i may point to memory holding data
	// from parameter j, as a constructor's result holds what it was given.
	Holds []params
	// Stores lists the parameters stored into memory another one points to.
	Stores []storeEdge
	// Escapes lists the parameters that reach a long-lived location.
	Escapes []escape
	// Waits has bit j set when the function waits on what parameter j
	// points to, as a Close method that waits for its goroutines does.
	Waits params
	// Unread has bit j set when the function never reads request data that
	// parameter j could carry, so a goroutine running it does not either.
	Unread params
	// Arity is the number of parameters, the receiver included.
	Arity int
}

// storeEdge records that the function stores data from parameter From at
// Path inside the object parameter Into points to.
type storeEdge struct {
	Path       path
	Into, From int
}

// escape records that data from parameter Param escapes the request, as How
// says.
type escape struct {
	How       string // what happens to the value: "stored in package-level variable last"
	Param     int
	Goroutine bool // the value reaches a goroutine, which the caller may still wait for
}

func (*summary) AFact() {}

func (s *summary) String() string {
	var parts []string
	for i := range s.Returns {
		if s.Returns[i] != 0 {
			parts = append(parts, fmt.Sprintf("result %d <- %s", i, paramList(s.Returns[i])))
		}
		if s.Holds[i] != 0 {
			parts = append(parts, fmt.Sprintf("result %d holds %s", i, paramList(s.Holds[i])))
		}
	}
	for _, st := range s.Stores {
		parts = append(parts, fmt.Sprintf("param %d -> param %d%s", st.From, st.Into, st.Path))
	}
	for _, e := range s.Escapes {
		parts = append(parts, fmt.Sprintf("param %d %s", e.Param, e.How))
	}
	if s.Waits != 0 {
		parts = append(parts, "waits on "+paramList(s.Waits))
	}
	if s.Unread != 0 {
		parts = append(parts, "never reads "+paramList(s.Unread))
	}
	return strings.Join(parts, "; ")
}

func (s *summary) empty() bool {
	return len(s.Stores) == 0 && len(s.Escapes) == 0 && s.Unread == 0 && s.Waits == 0 &&
		!slices.ContainsFunc(s.Returns, nonZero) && !slices.ContainsFunc(s.Holds, nonZero)
}

func nonZero(set params) bool { return set != 0 }

// paramList renders a parameter set as "param 0, param 2".
func paramList(set params) string {
	var names []string
	for i := range set.all() {
		names = append(names, fmt.Sprintf("param %d", i))
	}
	return strings.Join(names, ", ")
}

// params is a set of parameters, by index. Parameters from maxParams on are
// never in it, so data from them is not tracked: functions that take that
// many are rare, and generated.
type params uint64

const maxParams = 64

func (set params) has(i int) bool { return i < maxParams && set&(1<<i) != 0 }

// with returns set with parameter i added, if it can hold it.
func (set params) with(i int) params {
	if i >= maxParams {
		return set
	}
	return set | 1<<i
}

// all yields the parameters in set, in order.
func (set params) all() iter.Seq[int] {
	return func(yield func(int) bool) {
		for rest := uint64(set); rest != 0; rest &= rest - 1 {
			if !yield(bits.TrailingZeros64(rest)) {
				return
			}
		}
	}
}
