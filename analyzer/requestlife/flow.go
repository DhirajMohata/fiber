package requestlife

import (
	"cmp"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// taint is the request data a value may hold in its own bytes: a string or
// byte slice viewing request memory, the context itself, or data a parameter
// of the summarized function brought in.
type taint struct {
	src    *source // the earliest request source found to reach it
	params params  // data from the parameters of the function being summarized
}

func (t taint) empty() bool { return t.src == nil && t.params == 0 }

func (t *taint) join(u taint) bool {
	changed := false
	if u.src.better(t.src) {
		t.src = u.src
		changed = true
	}
	if p := t.params | u.params; p != t.params {
		t.params = p
		changed = true
	}
	return changed
}

// info is what a value, or the contents of a location, may hold: request data
// of its own and the locations it may point to.
type info struct {
	pts map[loc]bool
	taint
}

func (i info) empty() bool { return i.taint.empty() && len(i.pts) == 0 }

func (i *info) join(j info) bool {
	changed := i.taint.join(j.taint)
	for l := range j.pts {
		if !i.pts[l] {
			if i.pts == nil {
				i.pts = map[loc]bool{}
			}
			i.pts[l] = true
			changed = true
		}
	}
	return changed
}

// sortedLocs returns the locations in source order, so that what is reported
// does not depend on map iteration.
func sortedLocs(set map[loc]bool) []loc {
	return slices.SortedFunc(maps.Keys(set), func(a, b loc) int {
		return cmp.Or(cmp.Compare(a.obj.Pos(), b.obj.Pos()), strings.Compare(a.path.String(), b.path.String()))
	})
}

func pointsTo(l loc) info {
	return info{pts: map[loc]bool{l: true}}
}

// region is a declared function together with the function literals inside
// it. They are solved as one, so a literal that writes a variable it captured
// changes what the enclosing function later reads from it.
type region struct {
	c      *checker
	root   *ssa.Function
	member map[*ssa.Function]bool // root and its literals
	// alias maps a free variable to the values captured for it, and a
	// parameter of a literal called in the region to the arguments passed.
	alias    map[ssa.Value][]ssa.Value
	vals     map[ssa.Value]*info          // what each value may hold
	mem      map[ssa.Value]map[path]*info // what each object holds, by path
	rets     map[*ssa.Function][]result
	reached  map[ssa.Value]taint                    // reachValue's results during one pass
	memTypes map[loc]types.Type                     // the type of the memory at a location, nil when unknown
	joins    map[ssa.Instruction]map[ssa.Value]bool // what instructions wait on, once solved
	sum      *summary                               // root's summary, filled in by check
	funcs    []*ssa.Function                        // the members, root first
	changed  bool                                   // whether the current pass added anything
	work     int                                    // memory locations looked at, bounded by maxWork
}

func newRegion(c *checker, root *ssa.Function) *region {
	r := &region{
		c:        c,
		root:     root,
		member:   map[*ssa.Function]bool{},
		alias:    map[ssa.Value][]ssa.Value{},
		vals:     map[ssa.Value]*info{},
		mem:      map[ssa.Value]map[path]*info{},
		rets:     map[*ssa.Function][]result{},
		reached:  map[ssa.Value]taint{},
		memTypes: map[loc]types.Type{},
		joins:    map[ssa.Instruction]map[ssa.Value]bool{},
	}
	r.funcs = withLiterals(root)
	for _, fn := range r.funcs {
		r.member[fn] = true
		for i, p := range fn.Params {
			r.flow(p, r.param(fn, i, p))
		}
	}
	r.forEachInstr(func(instr ssa.Instruction) {
		switch instr := instr.(type) {
		case *ssa.MakeClosure:
			fn, ok := instr.Fn.(*ssa.Function)
			if !ok {
				return
			}
			for i, b := range instr.Bindings {
				r.alias[fn.FreeVars[i]] = append(r.alias[fn.FreeVars[i]], b)
			}
		case ssa.CallInstruction:
			call := instr.Common()
			if callee := call.StaticCallee(); r.member[callee] {
				for i, arg := range call.Args {
					r.alias[callee.Params[i]] = append(r.alias[callee.Params[i]], arg)
				}
			}
		}
	})
	return r
}

// withLiterals returns fn followed by the function literals inside it, at any
// depth.
func withLiterals(fn *ssa.Function) []*ssa.Function {
	funcs := []*ssa.Function{fn}
	for _, anon := range fn.AnonFuncs {
		funcs = append(funcs, withLiterals(anon)...)
	}
	return funcs
}

// param returns what parameter i of fn holds on entry: the object it points
// to, the root's parameter bit, and for a Fiber context, the context.
func (r *region) param(fn *ssa.Function, i int, p *ssa.Parameter) info {
	val := pointsTo(loc{obj: p})
	if fn == r.root {
		val.params = val.params.with(i)
	}
	if r.c.fiber.isContext(p.Type()) {
		val.src = &source{name: p.Name(), pos: p.Pos(), kind: contextSource}
	}
	return val
}

func (r *region) forEachInstr(f func(ssa.Instruction)) {
	for _, fn := range r.funcs {
		for instr := range instrs(fn) {
			f(instr)
		}
	}
}

// nonEmpty reports whether the string v is never empty: a constant, or a
// concatenation with one.
func nonEmpty(v ssa.Value) bool {
	switch v := v.(type) {
	case *ssa.Const:
		return v.Value != nil && constant.StringVal(v.Value) != ""
	case *ssa.BinOp:
		return v.Op == token.ADD && (nonEmpty(v.X) || nonEmpty(v.Y))
	}
	return false
}

// instrs yields the instructions of fn, block by block.
func instrs(fn *ssa.Function) iter.Seq[ssa.Instruction] {
	return func(yield func(ssa.Instruction) bool) {
		for _, b := range fn.Blocks {
			for _, instr := range b.Instrs {
				if !yield(instr) {
					return
				}
			}
		}
	}
}

// solve propagates what values hold until nothing changes. Everything only
// grows, so this terminates. It reports false when it gave up at maxWork.
func (r *region) solve() bool {
	for r.changed = true; r.changed; {
		r.changed = false
		clear(r.reached)
		for v, tos := range r.alias {
			for _, to := range tos {
				r.flow(v, r.of(to))
			}
		}
		r.forEachInstr(func(instr ssa.Instruction) {
			if r.work <= r.c.maxWork {
				r.visit(instr)
			}
		})
		if r.work > r.c.maxWork {
			return false
		}
	}
	return true
}

// maxWork bounds the memory locations a region looks at while it is solved.
// Handlers and the libraries they call stay far below it; only large
// generated functions, such as the compiler's rewrite rules, reach it.
const maxWork = 250_000

// dst returns what v holds, for adding to, or nil when v cannot reference
// memory, as integers and booleans cannot.
func (r *region) dst(v ssa.Value) *info {
	if !holdsRefs(v.Type()) {
		return nil
	}
	cur, ok := r.vals[v]
	if !ok {
		cur = &info{}
		r.vals[v] = cur
	}
	return cur
}

// flow adds val to what v may hold.
func (r *region) flow(v ssa.Value, val info) {
	if d := r.dst(v); d != nil && d.join(val) {
		r.changed = true
	}
}

// of returns what the value v may hold. The result is shared: callers that
// add to it must join it into a value of their own.
func (r *region) of(v ssa.Value) info {
	if cur, ok := r.vals[v]; ok {
		return *cur
	}
	switch v.(type) {
	case *ssa.Alloc, *ssa.Global, *ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeChan:
		// An object points to itself; nothing else flows into it.
		val := pointsTo(loc{obj: v})
		r.vals[v] = &val
		return val
	default:
		return info{}
	}
}

// write adds val to the contents of l.
func (r *region) write(l loc, val info) {
	if val.empty() {
		return
	}
	paths := r.mem[l.obj]
	if paths == nil {
		paths = map[path]*info{}
		r.mem[l.obj] = paths
	}
	cur := paths[l.path]
	if cur == nil {
		cur = &info{}
		paths[l.path] = cur
	}
	if cur.join(val) {
		r.changed = true
	}
}

// store adds val to every location addr may point to, extended by step.
func (r *region) store(addr ssa.Value, step path, val info) {
	for l := range r.of(addr).pts {
		if next, ok := r.at(l, step); ok {
			r.write(next, val)
		}
	}
}

// read adds to dst what a value of type typ, read at addr extended by step,
// may hold, and reports whether dst changed. Only strings, byte slices and
// contexts take on the request data of addr itself: a pointer stored in a
// request object, like its *App, is not request memory.
func (r *region) read(addr ssa.Value, step path, typ types.Type, dst *info) bool {
	if dst == nil {
		return false
	}
	a := r.of(addr)
	changed := false
	for l := range a.pts {
		at, ok := r.at(l, step)
		if !ok {
			continue
		}
		var got info
		r.contents(at, &got)
		if !carries(typ) || got.src != nil && got.src.kind == boundSource && !bindable(typ) {
			got.taint = taint{} // a number, []int or time.Time bound from the request is a copy
		}
		if dst.join(got) {
			changed = true
		}
		if external(at.obj) && typeHas(typ, 0, isPointerLike) {
			// What a pointer of another frame's object points to is not known
			// here, but it is reachable from that object.
			if dst.join(pointsTo(loc{obj: at.obj, path: at.path.then(derefPath)})) {
				changed = true
			}
		}
	}
	if holdsBytes(typ) || r.c.fiber.isContext(typ) {
		t := a.taint
		if t.src != nil && t.src.kind == parsedSource {
			t.src = nil
		}
		if dst.taint.join(t) {
			changed = true
		}
	}
	return changed
}

// load reads into v what reading addr, extended by step, yields.
func (r *region) load(v, addr ssa.Value, step path) {
	if r.read(addr, step, v.Type(), r.dst(v)) {
		r.changed = true
	}
}

// external reports whether obj is memory the region did not create: a
// package-level variable, what a parameter points to, or a call's result.
func external(obj ssa.Value) bool {
	switch obj.(type) {
	case *ssa.Global, *ssa.Parameter, *ssa.Call:
		return true
	default:
		return false
	}
}

// contents adds to dst what was stored at l: at l itself, at a location that
// contains it, or inside the value at l (a field of a struct read whole), but
// not behind a pointer stored there. It reports whether dst changed.
func (r *region) contents(l loc, dst *info) bool {
	changed := false
	r.work += len(r.mem[l.obj])
	for at, cur := range r.mem[l.obj] {
		if within(l.path, at) && dst.join(*cur) {
			changed = true
		}
	}
	return changed
}

// reachValue is reach for the value v, remembered until the next pass, which
// starts over whenever memory changed.
func (r *region) reachValue(v ssa.Value) taint {
	if t, ok := r.reached[v]; ok {
		return t
	}
	t := r.reach(r.of(v), r.c.handlerOf(v.Parent()))
	r.reached[v] = t
	return t
}

// reach returns the request data held by val and by all memory reachable from
// it. Given a handler, it leaves out data other handlers read: handlers
// declared in one function are solved together, so what one stores in shared
// memory also reaches the others.
func (r *region) reach(val info, handler ast.Node) taint {
	own := func(t taint) taint {
		if handler != nil && t.src != nil && !readIn(handler, t.src) {
			t.src = nil
		}
		return t
	}
	t := own(val.taint)
	for l := range r.reachable(val.pts) {
		r.work += len(r.mem[l.obj])
		for cur := range r.stored(l) {
			t.join(own(cur.taint))
		}
	}
	return t
}

// reachable yields the locations in pts and those reachable from them through
// memory, each once.
func (r *region) reachable(pts map[loc]bool) iter.Seq[loc] {
	return func(yield func(loc) bool) {
		seen := map[loc]bool{}
		queue := slices.Collect(maps.Keys(pts))
		for len(queue) > 0 {
			l := queue[0]
			queue = queue[1:]
			if seen[l] {
				continue
			}
			seen[l] = true
			if !yield(l) {
				return
			}
			for cur := range r.stored(l) {
				queue = slices.AppendSeq(queue, maps.Keys(cur.pts))
			}
		}
	}
}

// stored yields what memory holds at l, under any path that overlaps it.
func (r *region) stored(l loc) iter.Seq[*info] {
	return func(yield func(*info) bool) {
		for at, cur := range r.mem[l.obj] {
			if overlaps(l.path, at) && !yield(cur) {
				return
			}
		}
	}
}

// shift moves every location of val by step: the address of a field or an
// element of what val points to, through a pointer or slice of type ptrType.
func (r *region) shift(val info, step path, ptrType types.Type) info {
	out := info{taint: val.taint}
	want := pointee(ptrType)
	for l := range val.pts {
		if t := r.typeAt(l); t != nil && want != nil && !sameLayout(t, want) {
			continue // l is not memory of the type the program addresses
		}
		if next, ok := r.at(l, step); ok {
			if out.pts == nil {
				out.pts = map[loc]bool{}
			}
			out.pts[next] = true
		}
	}
	return out
}

// visit applies what instr does to the values and memory it touches.
func (r *region) visit(instr ssa.Instruction) {
	switch in := instr.(type) {
	case *ssa.Phi:
		for _, e := range in.Edges {
			r.flow(in, r.of(e))
		}
	case *ssa.UnOp:
		switch in.Op {
		case token.MUL:
			r.load(in, in.X, path{})
		case token.ARROW:
			r.load(in, in.X, anyElem)
		default:
		}
	case *ssa.FieldAddr:
		r.flow(in, r.shift(r.of(in.X), pathOf(fieldStep, in.Field), in.X.Type()))
	case *ssa.IndexAddr:
		r.flow(in, r.shift(r.of(in.X), element(in.X, in.Index), in.X.Type()))
	case *ssa.Field:
		r.flow(in, r.field(in.X, in.Field, pathOf(fieldStep, in.Field), in.Type()))
	case *ssa.Index, *ssa.Range, *ssa.Slice, *ssa.ChangeType, *ssa.ChangeInterface,
		*ssa.MakeInterface, *ssa.TypeAssert, *ssa.SliceToArrayPointer:
		// The value is its first operand, or a part of it.
		if v, ok := in.(ssa.Value); ok {
			r.flow(v, r.of(*instr.Operands(nil)[0]))
		}
	case *ssa.Lookup:
		r.load(in, in.X, anyElem)
	case *ssa.Next:
		r.load(in, in.Iter, anyElem)
	case *ssa.Convert:
		if !copies(in) {
			r.flow(in, r.of(in.X))
		}
	case *ssa.BinOp:
		// A concatenation returns its only non-empty operand as it is.
		if in.Op == token.ADD && isString(in.Type()) && !nonEmpty(in.X) && !nonEmpty(in.Y) {
			r.flow(in, r.of(in.X))
			r.flow(in, r.of(in.Y))
		}
	case *ssa.Extract:
		if _, isCall := in.Tuple.(*ssa.Call); !isCall {
			r.flow(in, r.of(in.Tuple))
		}
	case *ssa.Select:
		for _, st := range in.States {
			if st.Dir == types.RecvOnly {
				r.load(in, st.Chan, anyElem)
			} else {
				r.store(st.Chan, anyElem, r.of(st.Send))
			}
		}
	case *ssa.MakeClosure:
		for _, b := range in.Bindings {
			r.flow(in, r.of(b))
		}
	case *ssa.Store:
		r.storeFields(in.Addr, in.Val, 0, path{}, in.Val.Type())
	case *ssa.MapUpdate:
		r.store(in.Map, anyElem, r.of(in.Key))
		r.store(in.Map, anyElem, r.of(in.Value))
	case *ssa.Send:
		r.store(in.Chan, anyElem, r.of(in.X))
	case *ssa.Return:
		rets := r.rets[in.Parent()]
		if rets == nil {
			rets = make([]result, len(in.Results))
		}
		for i, res := range in.Results {
			if rets[i].val.join(r.of(res)) {
				r.changed = true
			}
		}
		r.rets[in.Parent()] = rets
	case *ssa.Call:
		r.setResults(in, r.callResults(in.Common(), in))
	case ssa.CallInstruction:
		r.callResults(in.Common(), nil)
	}
}

// result is what one result of a call may hold: as its value, and in the
// memory it points to.
type result struct {
	val  info
	held taint
}

// setResults spreads per-result information over a call's value, or over the
// Extract instructions that take its results apart. A result that holds
// request data in its memory points to the call as an object.
func (r *region) setResults(call *ssa.Call, results []result) {
	if len(results) == 0 {
		return
	}
	if _, tuple := call.Type().(*types.Tuple); !tuple {
		r.flow(call, r.resultVal(call, 0, results[0]))
		return
	}
	for _, ref := range *call.Referrers() {
		if ext, ok := ref.(*ssa.Extract); ok {
			r.flow(ext, r.resultVal(call, ext.Index, results[ext.Index]))
		}
	}
}

// resultVal returns what result i of call holds as a value, pointing to the
// call's memory for that result when it holds request data.
func (r *region) resultVal(call *ssa.Call, i int, res result) info {
	var val info
	val.join(res.val)
	if !res.held.empty() {
		l := loc{obj: call, path: pathOf(resultStep, i)}
		r.write(l, info{taint: res.held})
		val.join(pointsTo(l))
	}
	return val
}

// callResults returns what each result of the call may hold, and records what
// the callee stores into memory its arguments point to. site is the call
// instruction when it has a value.
func (r *region) callResults(call *ssa.CallCommon, site *ssa.Call) []result {
	if b, ok := call.Value.(*ssa.Builtin); ok {
		return r.builtin(b.Name(), call.Args, site)
	}
	if fc, ok := r.c.fiber.classify(call); ok {
		return r.fiberResults(call, fc)
	}
	if callee := call.StaticCallee(); r.member[callee] {
		return r.rets[callee]
	}
	s := r.calleeSummary(call)
	if s == nil {
		return nil
	}
	for _, st := range s.Stores {
		from := call.Args[st.From]
		r.store(call.Args[st.Into], st.Path, info{taint: r.reachValue(from), pts: r.of(from).pts})
	}
	results := make([]result, len(s.Returns))
	sig := call.Signature().Results()
	for i := range results {
		results[i].val = r.fromArgs(call, s.Returns[i])
		if slice, ok := sig.At(i).Type().Underlying().(*types.Slice); ok && !holdsRefs(slice.Elem()) {
			continue // a generic callee copied plain values, like the bytes of a []byte
		}
		for j := range s.Holds[i].all() {
			results[i].held.join(r.derive(call, r.reachValue(call.Args[j]), helperSource))
		}
	}
	return results
}

// storeFields stores the part of v at path step, of type typ and inside its
// field k, at addr extended by step. A struct is stored one field at a time,
// nested ones included, so a struct copied from another keeps them apart.
func (r *region) storeFields(addr, v ssa.Value, k int, step path, typ types.Type) {
	st := structOf(typ)
	switch {
	case st != nil:
		for f := range st.NumFields() {
			if step.Len == 0 {
				k = f
			}
			r.storeFields(addr, v, k, step.then(pathOf(fieldStep, f)), st.Field(f).Type())
		}
	case step.Len == 0:
		r.store(addr, path{}, r.of(v))
	default:
		r.store(addr, step, r.field(v, k, step, typ))
	}
}

// fromArgs returns what a result holding data from the arguments in set holds.
func (r *region) fromArgs(call *ssa.CallCommon, set params) info {
	var val info
	for j := range set.all() {
		arg := call.Args[j]
		val.join(info{taint: r.derive(call, r.reachValue(arg), helperSource), pts: r.of(arg).pts})
	}
	return val
}

// field returns what the field of struct value x at path step, which starts
// with field k, may hold, of type typ. It tells fields apart when x was loaded
// from memory or returned by a callee whose summary does, and is all of x
// otherwise.
func (r *region) field(x ssa.Value, k int, step path, typ types.Type) info {
	call, i := (*ssa.Call)(nil), 0
	switch x := x.(type) {
	case *ssa.Field:
		return r.field(x.X, x.Field, pathOf(fieldStep, x.Field).then(step), typ)
	case *ssa.UnOp:
		if x.Op == token.MUL {
			var val info
			r.read(x.X, step, typ, &val)
			return val
		}
	case *ssa.Call:
		call = x
	case *ssa.Extract:
		if c, ok := x.Tuple.(*ssa.Call); ok {
			call, i = c, x.Index
		}
	}
	if call == nil || typeHas(typ, 0, isPointerLike) || r.member[call.Call.StaticCallee()] {
		return r.of(x)
	}
	s := r.calleeSummary(&call.Call)
	if _, fiberCall := r.c.fiber.classify(&call.Call); fiberCall || s == nil || i >= len(s.Fields) || s.Fields[i] == nil {
		return r.of(x)
	}
	return r.fromArgs(&call.Call, s.Fields[i][k])
}

// fields returns, for each struct result of the region's function, the
// parameters each field may hold data from, when every return loads the
// struct from memory, as returning a composite literal does.
func (r *region) fields() [][]params {
	results := r.root.Signature.Results()
	out := make([][]params, results.Len())
	for i := range out {
		if st := structOf(results.At(i).Type()); st != nil {
			out[i] = make([]params, st.NumFields())
		}
	}
	for _, b := range r.root.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}
		for i, res := range ret.Results {
			load, ok := res.(*ssa.UnOp)
			if !ok || load.Op != token.MUL {
				out[i] = nil // not a struct loaded from memory: fields unknown
			}
			if out[i] == nil {
				continue
			}
			for k := range out[i] {
				var val info
				r.read(load.X, pathOf(fieldStep, k), structOf(res.Type()).Field(k).Type(), &val)
				out[i][k] |= val.params
			}
		}
	}
	if !slices.ContainsFunc(out, func(f []params) bool { return f != nil }) {
		return nil
	}
	return out
}

func structOf(t types.Type) *types.Struct {
	if st, ok := t.Underlying().(*types.Struct); ok {
		return st
	}
	return nil
}

// copied returns what append or copy, called with args, copies into the
// elements of args[0], or nil when they cannot point to memory.
func (r *region) copied(args ...ssa.Value) *info {
	if len(args) != 2 || !holdsRefs(elem(args[0].Type())) {
		return nil
	}
	var elems info
	r.read(args[1], anyElem, elem(args[0].Type()), &elems)
	return &elems
}

// builtin returns what the results of a call to a builtin may hold, and
// applies what it does to memory.
func (r *region) builtin(name string, args []ssa.Value, site *ssa.Call) []result {
	if name == "ssa:wrapnilchk" || types.Unsafe.Scope().Lookup(name) != nil {
		// ssa:wrapnilchk returns its argument, and unsafe.String, Slice and
		// the like return views of the memory they are given.
		return []result{{val: r.of(args[0])}}
	}
	switch name {
	case "append":
		// The result is args[0]'s array, or a new one. s[:0:0] has no room, so
		// appending to it always allocates, as slices.Clone does.
		out := pointsTo(loc{obj: site})
		if !emptyCap(args[0]) {
			out.join(r.of(args[0]))
		}
		if elems := r.copied(args...); elems != nil {
			for l := range out.pts {
				if next, ok := r.at(l, anyElem); ok {
					r.write(next, *elems)
				}
			}
		}
		return []result{{val: out}}
	case "copy":
		if elems := r.copied(args...); elems != nil {
			r.store(args[0], anyElem, *elems)
		}
	case "min", "max":
		var val info
		for _, arg := range args {
			val.join(r.of(arg))
		}
		return []result{{val: val}}
	}
	return nil
}

// copies reports whether a conversion yields new memory: all do except those
// through unsafe.Pointer.
func copies(c *ssa.Convert) bool {
	return !isUnsafePointer(c.X.Type()) && !isUnsafePointer(c.Type())
}

func isUnsafePointer(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.UnsafePointer
}

// holdsRefs reports whether a value of type t can point to memory. Values of
// other types (numbers, booleans, structs of them) are copied on assignment.
func holdsRefs(t types.Type) bool {
	return typeHas(t, 0, func(t types.Type) bool { return isPointerLike(t) || isString(t) })
}

// carries reports whether a value of type t can hold request data, or point
// to memory that does: anything but numbers, booleans and pointers to them.
func carries(t types.Type) bool {
	return typeHas(t, deep, func(t types.Type) bool {
		switch u := t.Underlying().(type) {
		case *types.Basic:
			return u.Info()&types.IsString != 0 || u.Kind() == types.UnsafePointer
		case *types.Slice:
			return isByte(u.Elem())
		case *types.Interface, *types.Signature:
			return true
		default:
			return false
		}
	})
}

func isPointerLike(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return true
	default:
		return isUnsafePointer(t)
	}
}

// bindable reports whether the binder can put a string into a value of type
// t through its exported fields, pointers, slices and maps. The binder sets
// fields through reflection, so it never writes unexported ones, like those of
// a time.Time. An interface or a type parameter can hold a string.
func bindable(t types.Type) bool {
	return typeHas(t, deep|exported, func(t types.Type) bool {
		switch u := t.Underlying().(type) {
		case *types.Slice:
			return isByte(u.Elem())
		case *types.Interface:
			return true
		default:
			return isString(u)
		}
	})
}

// holdsBytes reports whether a value of type t can view a byte buffer
// directly, as strings, byte slices and containers of them do, rather than
// through a pointer or an interface. A type parameter may be a string.
func holdsBytes(t types.Type) bool {
	return typeHas(t, 0, func(t types.Type) bool {
		if _, ok := t.(*types.TypeParam); ok || isString(t) {
			return true
		}
		s, ok := t.Underlying().(*types.Slice)
		return ok && isByte(s.Elem())
	})
}

// look says what typeHas looks through besides arrays, slices, maps and
// struct fields.
type look uint8

const (
	deep     look = 1 << iota // what pointers and channels lead to
	exported                  // only exported or embedded fields, the ones reflection sets
)

// typeHas reports whether pred holds for t, the elements of its arrays,
// slices and maps, the keys of its maps or the fields of its structs, and
// with deep, what its pointers and channels lead to.
func typeHas(t types.Type, how look, pred func(types.Type) bool) bool {
	seen := map[types.Type]bool{}
	var has func(t types.Type) bool
	has = func(t types.Type) bool {
		if seen[t] {
			return false
		}
		seen[t] = true
		if pred(t) {
			return true
		}
		switch u := t.Underlying().(type) {
		case *types.Array:
			return has(u.Elem())
		case *types.Slice:
			return has(u.Elem())
		case *types.Map:
			return has(u.Key()) || has(u.Elem())
		case *types.Pointer:
			return how&deep != 0 && has(u.Elem())
		case *types.Chan:
			return how&deep != 0 && has(u.Elem())
		case *types.Struct:
			for i := range u.NumFields() {
				if f := u.Field(i); (how&exported == 0 || f.Exported() || f.Embedded()) && has(f.Type()) {
					return true
				}
			}
		case *types.Tuple:
			for i := range u.Len() {
				if has(u.At(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	return has(t)
}

// elem returns the element type of a slice, or of a type parameter whose
// constraint is a single slice type, such as S ~[]E.
func elem(t types.Type) types.Type {
	u := t.Underlying()
	if iface, ok := u.(*types.Interface); ok && iface.NumEmbeddeds() == 1 {
		u = iface.EmbeddedType(0)
		if union, ok := u.(*types.Union); ok && union.Len() == 1 {
			u = union.Term(0).Type()
		}
		u = u.Underlying()
	}
	if s, ok := u.(*types.Slice); ok {
		return s.Elem()
	}
	return types.Typ[types.Invalid]
}

const contextPath = "context"

// isStdContext reports whether t is context.Context.
func isStdContext(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == "Context" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == contextPath
}

func isError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

func isByte(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Byte
}

func isString(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}
