package requestlife

import (
	"fmt"
	"slices"
	"strings"
)

// summary is what a function does with the request data its callers pass in.
// It is exported as an object fact, so a call into another package is judged
// by the callee's body. A function that copies its argument (strings.Clone,
// utils.CopyString) has no Returns edge for it; one that may hand it back
// (strings.TrimSpace, strings.ToUpper when there is nothing to change) has.
type summary struct {
	// Returns[i] has bit j set when result i may hold data from parameter j.
	Returns []uint64
	// Holds[i] has bit j set when result i may point to memory holding data
	// from parameter j, as a constructor's result holds what it was given.
	Holds []uint64
	// Stores lists the parameters stored into memory another one points to.
	Stores []storeEdge
	// Escapes lists the parameters that reach a long-lived location.
	Escapes []escape
	// Arity is the number of parameters, the receiver included.
	Arity int
	// Signals is set when the function sends on a channel, closes one or calls
	// a Done method, so a goroutine running it can be waited for.
	Signals bool
}

type storeEdge struct {
	Into, From int
}

type escape struct {
	How       string // what happens to the value: "stored in package-level variable last"
	Param     int
	Goroutine bool // the value reaches a goroutine, which the caller may still wait for
}

func (*summary) AFact() {}

func (s *summary) String() string {
	var parts []string
	for i, from := range s.Returns {
		if from != 0 {
			parts = append(parts, fmt.Sprintf("result %d <- %s", i, bits(from)))
		}
	}
	for i, from := range s.Holds {
		if from != 0 {
			parts = append(parts, fmt.Sprintf("result %d holds %s", i, bits(from)))
		}
	}
	for _, st := range s.Stores {
		parts = append(parts, fmt.Sprintf("param %d -> param %d", st.From, st.Into))
	}
	for _, e := range s.Escapes {
		parts = append(parts, fmt.Sprintf("param %d %s", e.Param, e.How))
	}
	if s.Signals {
		parts = append(parts, "signals")
	}
	return strings.Join(parts, "; ")
}

func (s *summary) empty() bool {
	return len(s.Stores) == 0 && len(s.Escapes) == 0 && !s.Signals && !s.returns()
}

func (s *summary) returns() bool {
	for _, from := range append(s.Returns, s.Holds...) {
		if from != 0 {
			return true
		}
	}
	return false
}

func (s *summary) addStore(into, from int) {
	if e := (storeEdge{Into: into, From: from}); !slices.Contains(s.Stores, e) {
		s.Stores = append(s.Stores, e)
	}
}

func (s *summary) addEscape(e escape) {
	for _, old := range s.Escapes {
		if old.Param == e.Param {
			return
		}
	}
	s.Escapes = append(s.Escapes, e)
}

// bits renders a parameter set as "param 0, param 2".
func bits(set uint64) string {
	var names []string
	for i := range 64 {
		if set&(1<<i) != 0 {
			names = append(names, fmt.Sprintf("param %d", i))
		}
	}
	return strings.Join(names, ", ")
}
