package requestlife

import (
	"fmt"
	"iter"
	"math/bits"
	"slices"
	"strings"
)

// summary is what a func does with data its callers pass in. It's exported
// as a fact, so calls into other packages are judged by the callee's body:
// strings.Clone has no Returns edge, strings.TrimSpace has one.
type summary struct {
	// Returns[i] bit j: result i may hold data from param j.
	Returns []params
	// Fields[i][k] bit j, if present: field k of struct result i may hold
	// data from param j.
	Fields [][]params
	// Holds[i] bit j: result i may point to memory holding data from param j,
	// like a constructor holding what it was given.
	Holds []params
	// Stores lists params stored into memory another param points to.
	Stores []storeEdge
	// Escapes lists params that reach a long-lived location.
	Escapes []escape
	// Waits bit j: the func waits on what param j points to, like a Close
	// that waits for its goroutines.
	Waits params
	// Unread bit j: the func never reads request data param j could carry,
	// so a goroutine running it doesn't either.
	Unread params
	// Arity counts params, receiver included.
	Arity int
}

// storeEdge records data from param From stored at Path in what param Into
// points to.
type storeEdge struct {
	Path       path
	Into, From int
}

// escape records data from param Param escaping the request, as How says.
type escape struct {
	How       string // e.g. "stored in package-level variable last"
	Param     int
	Goroutine bool // reaches a goroutine the caller may still wait for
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

// params is a bitset of param indexes. Params from maxParams on aren't
// tracked; funcs that big are rare and generated.
type params uint64

const maxParams = 64

func (set params) has(i int) bool { return i < maxParams && set&(1<<i) != 0 }

// with returns set plus param i, if it fits.
func (set params) with(i int) params {
	if i >= maxParams {
		return set
	}
	return set | 1<<i
}

// all yields the params in set, in order.
func (set params) all() iter.Seq[int] {
	return func(yield func(int) bool) {
		for rest := uint64(set); rest != 0; rest &= rest - 1 {
			if !yield(bits.TrailingZeros64(rest)) {
				return
			}
		}
	}
}
