package requestlife

import (
	"go/constant"
	"go/types"
	"math"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// loc is a path into an abstract object: an alloc, global or param of the
// region, or a call whose results point to memory.
type loc struct {
	obj  ssa.Value
	path path
}

// path is a list of steps into an object. Loops like n = n.next would grow it
// forever, so it stops at maxSteps and Deep collapses everything past that:
// deep locations of one object may share contents but never mix with
// shallower ones. Fields are exported because facts are gob-encoded.
type path struct {
	Steps [maxSteps]step
	Len   uint8
	Deep  bool
}

// step is one move into memory. N is the field, element or result index.
type step struct {
	N    int32
	Kind stepKind
}

type stepKind uint8

const (
	fieldStep  stepKind = iota + 1 // field N of a struct, ".N"
	elemStep                       // element N, "[N]"
	anyStep                        // unknown index, "[*]"
	derefStep                      // behind the pointer here, "*"
	resultStep                     // memory call result N points to, "#N"
)

const maxSteps = 4

var (
	anyElem   = pathOf(anyStep, 0)   // unknown index
	derefPath = pathOf(derefStep, 0) // everything behind a pointer
)

// pathOf returns a one-step path. An index too big for int32 (only a constant
// array index can be) becomes any element.
func pathOf(kind stepKind, i int) path {
	if i < 0 || i > math.MaxInt32 {
		kind, i = anyStep, 0
	}
	return path{Steps: [maxSteps]step{{Kind: kind, N: int32(i)}}, Len: 1}
}

func (p *path) steps() []step {
	return p.Steps[:p.Len]
}

// ended reports whether nothing can follow p: it's deep, or it's behind a
// pointer the region didn't set, where we know nothing, so all of it is one
// location.
func (p *path) ended() bool {
	return p.Deep || p.Len > 0 && p.Steps[p.Len-1].Kind == derefStep
}

// then appends q to p, capped at maxSteps.
func (p path) then(q path) path {
	for _, st := range q.steps() {
		if p.ended() {
			return p
		}
		if p.Len == maxSteps {
			p.Deep = true
			return p
		}
		p.Steps[p.Len] = st
		p.Len++
	}
	p.Deep = p.Deep || q.Deep && !p.ended()
	return p
}

func (p path) String() string {
	parts := make([]string, 0, p.Len+1)
	for _, st := range p.steps() {
		switch st.Kind {
		case fieldStep:
			parts = append(parts, "."+strconv.Itoa(int(st.N)))
		case elemStep:
			parts = append(parts, "["+strconv.Itoa(int(st.N))+"]")
		case anyStep:
			parts = append(parts, "[*]")
		case derefStep:
			parts = append(parts, "*")
		case resultStep:
			parts = append(parts, "#"+strconv.Itoa(int(st.N)))
		}
	}
	if p.Deep {
		parts = append(parts, "?")
	}
	return strings.Join(parts, "")
}

// at returns the location p leads to from l, or false when l's memory has no
// such field or element (only an imprecise merge of unrelated values gets
// there).
func (r *region) at(l loc, p path) (loc, bool) {
	t := r.typeAt(l)
	for _, st := range p.steps() {
		if t == nil {
			break
		}
		var ok bool
		if t, ok = stepType(t, st); !ok {
			return loc{}, false
		}
	}
	return loc{obj: l.obj, path: l.path.then(p)}, true
}

// typeAt returns the type of the memory at l, or nil if unknown.
func (r *region) typeAt(l loc) types.Type {
	if t, ok := r.memTypes[l]; ok {
		return t
	}
	t := objectType(l.obj)
	for _, st := range l.path.steps() {
		if st.Kind == resultStep {
			t = resultMemory(l.obj, int(st.N))
			continue
		}
		if t == nil {
			break
		}
		t, _ = stepType(t, st)
	}
	if l.path.Deep {
		t = nil
	}
	r.memTypes[l] = t
	return t
}

// objectType returns the type of an object's memory.
func objectType(obj ssa.Value) types.Type {
	switch obj := obj.(type) {
	case *ssa.Alloc, *ssa.Global, *ssa.Parameter:
		if p, ok := obj.Type().Underlying().(*types.Pointer); ok {
			return p.Elem()
		}
		return obj.Type()
	case *ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeChan:
		return obj.Type()
	case *ssa.Call:
		if _, ok := obj.Call.Value.(*ssa.Builtin); ok {
			return obj.Type() // append's new array
		}
		return nil // reached through "#i"
	default:
		return nil
	}
}

// resultMemory returns the type call result i points to, or nil if it's not
// a pointer.
func resultMemory(obj ssa.Value, i int) types.Type {
	call, ok := obj.(*ssa.Call)
	if !ok {
		return nil
	}
	if p, ok := call.Call.Signature().Results().At(i).Type().Underlying().(*types.Pointer); ok {
		return p.Elem()
	}
	return nil
}

// stepType returns the type st leads to from a t (nil if unknown), and false
// when a t has no such step.
func stepType(t types.Type, st step) (types.Type, bool) {
	switch st.Kind {
	case fieldStep:
		s, ok := t.Underlying().(*types.Struct)
		if !ok {
			return nil, !concrete(t)
		}
		if int(st.N) >= s.NumFields() {
			return nil, false
		}
		return s.Field(int(st.N)).Type(), true
	case elemStep, anyStep:
		switch u := t.Underlying().(type) {
		case *types.Array:
			return u.Elem(), true
		case *types.Slice:
			return u.Elem(), true
		case *types.Map:
			return u.Elem(), true
		case *types.Chan:
			return u.Elem(), true
		case *types.Pointer:
			if a, ok := u.Elem().Underlying().(*types.Array); ok {
				return a.Elem(), true
			}
		}
		return nil, !concrete(t)
	default:
		return nil, true // unknown
	}
}

// pointee returns the memory type a t addresses: a pointer's target or the
// array behind a slice; nil otherwise.
func pointee(t types.Type) types.Type {
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return u.Elem()
	case *types.Slice:
		return t
	default:
		return nil
	}
}

// sameLayout reports whether a t can be addressed as want: same type up to
// names, or an array behind a slice of its elements.
func sameLayout(t, want types.Type) bool {
	if types.Identical(t.Underlying(), want.Underlying()) {
		return true
	}
	s, isSlice := want.Underlying().(*types.Slice)
	a, isArray := t.Underlying().(*types.Array)
	return isSlice && isArray && types.Identical(a.Elem(), s.Elem())
}

// concrete reports whether t has a fixed layout, i.e. isn't an interface or
// type param.
func concrete(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Interface, *types.TypeParam:
		return false
	default:
		return true
	}
}

// overlaps reports whether paths p and q of one object can share memory: no
// common step names different fields or known elements.
func overlaps(p, q path) bool {
	_, ok := match(p, q)
	return ok
}

// within reports whether what's stored at q is part of the value at p: they
// overlap and q isn't behind a pointer stored in p.
func within(p, q path) bool {
	rest, ok := match(p, q)
	return ok && !slices.ContainsFunc(rest, func(st step) bool { return st.Kind == derefStep })
}

// match walks the common prefix of p and q and returns the rest of q, or
// false if a shared step differs. Deep steps sit past maxSteps, so they never
// take part.
func match(p, q path) ([]step, bool) {
	n := min(p.Len, q.Len)
	for i := range n {
		a, b := p.Steps[i], q.Steps[i]
		if a != b && (a.Kind != anyStep || !b.isElem()) && (b.Kind != anyStep || !a.isElem()) {
			return nil, false // two known elements differ, and neither is any
		}
	}
	return q.Steps[n:q.Len], true
}

func (st step) isElem() bool {
	return st.Kind == elemStep || st.Kind == anyStep
}

// element returns the path for an index into x: that exact element when the
// index is constant and x starts at its array's first element, any otherwise.
func element(x, index ssa.Value) path {
	if c, ok := index.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Int && fromStart(x) {
		if i, exact := constant.Int64Val(c.Value); exact {
			return pathOf(elemStep, int(i))
		}
	}
	return anyElem
}

// fromStart reports whether x starts at its memory's first element: an array
// pointer, a new slice, or a 0-based slice of one.
func fromStart(x ssa.Value) bool {
	switch x := x.(type) {
	case *ssa.Slice:
		return (x.Low == nil || isZero(x.Low)) && fromStart(x.X)
	case *ssa.SliceToArrayPointer:
		return fromStart(x.X)
	case *ssa.MakeSlice:
		return true
	default:
		_, ok := x.Type().Underlying().(*types.Pointer)
		return ok
	}
}

// emptyCap reports whether v is a slice expr with zero capacity.
func emptyCap(v ssa.Value) bool {
	s, ok := v.(*ssa.Slice)
	return ok && s.Max != nil && isZero(s.Max)
}

func isZero(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.Value != nil && c.Value.Kind() == constant.Int && constant.Sign(c.Value) == 0
}
