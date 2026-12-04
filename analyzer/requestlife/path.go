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

// loc is a path into an abstract object: an allocation, package-level
// variable or parameter of the region, or a call whose results point to
// memory.
type loc struct {
	obj  ssa.Value
	path path
}

// path is a list of steps into an object. A loop such as n = n.next would
// grow paths forever, so they stop at maxSteps, and Deep marks the steps past
// that bound, which collapse into one: deep locations of one object may share
// contents but never mix with shallower ones. The fields are exported for
// the gob encoding of facts, whose stores carry paths.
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
	anyStep                        // an element whose index is not known, "[*]"
	derefStep                      // what the pointer here points to, "*"
	resultStep                     // the memory result N of a call points to, "#N"
)

const maxSteps = 4

var (
	anyElem   = pathOf(anyStep, 0)   // an element whose index is not known
	derefPath = pathOf(derefStep, 0) // all the memory behind a pointer
)

// pathOf returns the path of one step. An index too large for a step, which
// only a constant index into an array can be, is taken as any element.
func pathOf(kind stepKind, i int) path {
	if i < 0 || i > math.MaxInt32 {
		kind, i = anyStep, 0
	}
	return path{Steps: [maxSteps]step{{Kind: kind, N: int32(i)}}, Len: 1}
}

func (p *path) steps() []step {
	return p.Steps[:p.Len]
}

// ended reports whether nothing can follow p: it is deep, or it reaches
// memory behind a pointer the region did not set, which is not known in any
// detail, so everything reachable from there is one location.
func (p *path) ended() bool {
	return p.Deep || p.Len > 0 && p.Steps[p.Len-1].Kind == derefStep
}

// then appends q to p, within maxSteps.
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

// at returns the location p leads to from l, and false when the memory at l
// has no such field or element: a location only an imprecise merge of
// unrelated values could produce.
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

// typeAt returns the type of the memory at l, or nil when it is not known.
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

// objectType returns the type of the memory an object is.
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
			return obj.Type() // the new array of an append
		}
		return nil // reached through "#i"
	default:
		return nil
	}
}

// resultMemory returns the type of the memory result i of a call points to,
// and nil when the result is not a pointer.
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

// stepType returns the type st leads to from memory of type t, nil when it is
// unknown, and false when memory of type t has no such step.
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
		return nil, true // not known
	}
}

// pointee returns the type of the memory a value of type t addresses: what
// a pointer points to, or the array behind a slice. It is nil otherwise.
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

// sameLayout reports whether memory of type t can be addressed as want: the
// same type up to names, or an array behind a slice of its elements.
func sameLayout(t, want types.Type) bool {
	if types.Identical(t.Underlying(), want.Underlying()) {
		return true
	}
	s, isSlice := want.Underlying().(*types.Slice)
	a, isArray := t.Underlying().(*types.Array)
	return isSlice && isArray && types.Identical(a.Elem(), s.Elem())
}

// concrete reports whether t has a fixed layout: not an interface or a type
// parameter, whose memory can be anything.
func concrete(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Interface, *types.TypeParam:
		return false
	default:
		return true
	}
}

// overlaps reports whether the locations at paths p and q of one object can
// share memory: no step of their common part names different fields or
// different known elements.
func overlaps(p, q path) bool {
	_, ok := match(p, q)
	return ok
}

// within reports whether what was stored at path q is part of the value at
// path p: the two overlap, and q does not lie behind a pointer stored in p.
func within(p, q path) bool {
	rest, ok := match(p, q)
	return ok && !slices.ContainsFunc(rest, func(st step) bool { return st.Kind == derefStep })
}

// match walks the common part of p and q and returns the rest of q, or false
// when a step of the common part differs. Deep steps come after maxSteps, so
// they are never part of it.
func match(p, q path) ([]step, bool) {
	n := min(p.Len, q.Len)
	for i := range n {
		a, b := p.Steps[i], q.Steps[i]
		if a != b && (a.Kind != anyStep || !b.isElem()) && (b.Kind != anyStep || !a.isElem()) {
			return nil, false // a known element differs from another, unless one is any
		}
	}
	return q.Steps[n:q.Len], true
}

func (st step) isElem() bool {
	return st.Kind == elemStep || st.Kind == anyStep
}

// element returns the path for an index into x: the element itself when the
// index is a constant and x starts at its array's first element, any element
// otherwise.
func element(x, index ssa.Value) path {
	if c, ok := index.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Int && fromStart(x) {
		if i, exact := constant.Int64Val(c.Value); exact {
			return pathOf(elemStep, int(i))
		}
	}
	return anyElem
}

// fromStart reports whether x addresses its memory from the first element: a
// pointer to an array, a new slice, or a slice of one of them from index 0.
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

// emptyCap reports whether v is a slice expression with a capacity of zero.
func emptyCap(v ssa.Value) bool {
	s, ok := v.(*ssa.Slice)
	return ok && s.Max != nil && isZero(s.Max)
}

func isZero(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.Value != nil && c.Value.Kind() == constant.Int && constant.Sign(c.Value) == 0
}
