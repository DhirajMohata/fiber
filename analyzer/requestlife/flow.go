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

// taint is request data a value holds in its own bytes: a string or []byte
// viewing request memory, the context itself, or data from a parameter.
type taint struct {
	srcs   []*source // the best source from each handler that reaches it
	params params    // params of the summarized func it came from
}

func (t taint) empty() bool { return len(t.srcs) == 0 && t.params == 0 }

func (t *taint) join(u taint) bool {
	changed := false
	for _, s := range u.srcs {
		i := slices.IndexFunc(t.srcs, func(old *source) bool { return old.scope == s.scope })
		switch {
		case i < 0:
			t.srcs = append(slices.Clip(t.srcs), s)
		case s.better(t.srcs[i]):
			t.srcs = slices.Clone(t.srcs) // other taints share the slice
			t.srcs[i] = s
		default:
			continue
		}
		changed = true
	}
	if p := t.params | u.params; p != t.params {
		t.params = p
		changed = true
	}
	return changed
}

// info is what a value or location may hold: its own request data plus the
// locations it may point to.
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

// sortedLocs sorts by source position so reports don't depend on map order.
func sortedLocs(set map[loc]bool) []loc {
	return slices.SortedFunc(maps.Keys(set), func(a, b loc) int {
		return cmp.Or(cmp.Compare(a.obj.Pos(), b.obj.Pos()), strings.Compare(a.path.String(), b.path.String()))
	})
}

func pointsTo(l loc) info {
	return info{pts: map[loc]bool{l: true}}
}

// region is a declared function plus the literals inside it, solved as one so
// a literal writing a captured variable changes what the outer func reads.
type region struct {
	c      *checker
	root   *ssa.Function
	member map[*ssa.Function]bool // root and its literals
	// alias maps a free variable to its captured values, and a param of a
	// literal called in the region to the args passed.
	alias    map[ssa.Value][]ssa.Value
	vals     map[ssa.Value]*info          // what each value may hold
	mem      map[ssa.Value]map[path]*info // what each object holds, by path
	rets     map[*ssa.Function][]result
	reached  map[ssa.Value]taint                    // reachValue cache, reset each pass
	memTypes map[loc]types.Type                     // nil when unknown
	joins    map[ssa.Instruction]map[ssa.Value]bool // what instructions wait on, once solved
	sum      *summary                               // root's summary, set by check
	funcs    []*ssa.Function                        // root first
	changed  bool                                   // this pass added something
	work     int                                    // locations looked at, capped by maxWork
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

// withLiterals returns fn and every literal nested in it.
func withLiterals(fn *ssa.Function) []*ssa.Function {
	funcs := []*ssa.Function{fn}
	for _, anon := range fn.AnonFuncs {
		funcs = append(funcs, withLiterals(anon)...)
	}
	return funcs
}

// literal returns the function of the region v refers to, if any.
func (r *region) literal(v ssa.Value) *ssa.Function {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.MakeClosure:
			v = x.Fn
		case *ssa.Function:
			if r.member[x] {
				return x
			}
			return nil
		default:
			return nil
		}
	}
}

// param returns what param i of fn holds on entry: its own object, the root's
// param bit, and the context itself when it's a Fiber ctx.
func (r *region) param(fn *ssa.Function, i int, p *ssa.Parameter) info {
	val := pointsTo(loc{obj: p})
	if fn == r.root {
		val.params = val.params.with(i)
	}
	if r.c.fiber.isContext(p.Type()) {
		val.srcs = []*source{r.c.newSource(p.Name(), p.Pos(), contextSource)}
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

// nonEmpty reports whether string v is never empty: a constant, or a concat
// with one.
func nonEmpty(v ssa.Value) bool {
	switch v := v.(type) {
	case *ssa.Const:
		return v.Value != nil && constant.StringVal(v.Value) != ""
	case *ssa.BinOp:
		return v.Op == token.ADD && (nonEmpty(v.X) || nonEmpty(v.Y))
	}
	return false
}

// instrs yields fn's instructions in block order.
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

// solve runs passes until nothing changes. Sets only grow, so it ends.
// Returns false if it hit maxWork.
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

// maxWork caps the memory locations a region looks at. Handlers and their
// libraries stay far below it; only huge generated code (the compiler's rewrite
// rules) hits it.
const maxWork = 250_000

// dst returns v's info to add to, or nil if v can't reference memory (ints,
// bools).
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

// of returns what v may hold. The result is shared, so copy it into your own
// info before adding to it.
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

// read adds to dst what a typ read at addr+step may hold and reports whether
// dst changed. Only strings, byte slices and contexts pick up addr's own request
// data: a pointer kept in a request object, like its *App, isn't request memory.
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
		// A number, []int or time.Time bound from the request is a copy.
		if !carries(typ) || !bindable(typ) && slices.ContainsFunc(got.srcs, kindIs(boundSource)) {
			got.taint = taint{}
		}
		if dst.join(got) {
			changed = true
		}
		if external(at.obj) && typeHas(typ, 0, isPointerLike) {
			// We can't see what another frame's pointer targets, but it's
			// reachable from that object.
			if dst.join(pointsTo(loc{obj: at.obj, path: at.path.then(derefPath)})) {
				changed = true
			}
		}
	}
	if holdsBytes(typ) || r.c.fiber.isContext(typ) {
		t := a.taint
		t.srcs = slices.DeleteFunc(slices.Clone(t.srcs), kindIs(parsedSource))
		if dst.taint.join(t) {
			changed = true
		}
	}
	return changed
}

// load reads addr+step into v.
func (r *region) load(v, addr ssa.Value, step path) {
	if r.read(addr, step, v.Type(), r.dst(v)) {
		r.changed = true
	}
}

// external reports whether obj is memory the region didn't create: a global,
// a param's pointee, or a call result.
func external(obj ssa.Value) bool {
	switch obj.(type) {
	case *ssa.Global, *ssa.Parameter, *ssa.Call:
		return true
	default:
		return false
	}
}

// contents adds to dst what's stored at l, at a location containing it, or
// inside it (a field of a struct read whole), but not behind a pointer stored
// there. Reports whether dst changed.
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

// reachValue caches reach for v until the next pass, which restarts whenever
// memory changed.
func (r *region) reachValue(v ssa.Value) taint {
	if t, ok := r.reached[v]; ok {
		return t
	}
	t := r.reach(r.of(v), r.c.handlerOf(v.Parent()))
	r.reached[v] = t
	return t
}

// reach returns the request data in val and all memory reachable from it.
// With a handler it drops data other handlers read: handlers declared in one
// func are solved together, so what one stores in shared memory reaches the
// rest too.
func (r *region) reach(val info, handler ast.Node) taint {
	own := func(t taint) taint {
		if handler != nil {
			t.srcs = slices.DeleteFunc(slices.Clone(t.srcs), func(s *source) bool { return !readIn(handler, s) })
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

// reachable yields pts and everything reachable from them through memory,
// each once.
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

// stored yields what memory holds at any path overlapping l.
func (r *region) stored(l loc) iter.Seq[*info] {
	return func(yield func(*info) bool) {
		for at, cur := range r.mem[l.obj] {
			if overlaps(l.path, at) && !yield(cur) {
				return
			}
		}
	}
}

// shift moves each location in val by step, i.e. takes a field or element
// address through a pointer or slice of type ptrType.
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

// visit applies instr's effect on values and memory.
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
		// The value is (part of) its first operand.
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
		// A concat with one non-empty operand returns that operand as is.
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

// result is what one call result may hold, as a value and in the memory it
// points to.
type result struct {
	val  info
	held taint
}

// setResults spreads per-result info over a call's value or its Extracts. A
// result holding request data in memory points to the call as an object.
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

// resultVal returns result i of call as a value, pointing at the call's
// memory for it when it holds request data.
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

// callResults returns what each result may hold and records what the callee
// stores through its args. site is the call when it has a value.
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
			continue // a generic callee copied plain values, like a []byte's bytes
		}
		for j := range s.Holds[i].all() {
			results[i].held.join(r.derive(call, r.reachValue(call.Args[j]), helperSource))
		}
	}
	return results
}

// storeFields stores v's part at step (type typ, inside field k) at
// addr+step. Structs go field by field, nested ones too, so a copied struct
// keeps its fields apart.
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

// fromArgs returns what a result fed by the args in set holds.
func (r *region) fromArgs(call *ssa.CallCommon, set params) info {
	var val info
	for j := range set.all() {
		arg := call.Args[j]
		val.join(info{taint: r.derive(call, r.reachValue(arg), helperSource), pts: r.of(arg).pts})
	}
	return val
}

// field returns what field k of struct x, at path step, may hold as typ.
// Fields are only told apart when x was loaded from memory or came from a
// callee whose summary splits them; otherwise it's all of x.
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

// fields returns, per struct result of root, the params each field may hold
// data from. Only when every return loads the struct from memory, as returning
// a composite literal does.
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
				out[i] = nil // not loaded from memory, fields unknown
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

// copied returns what append or copy puts into args[0]'s elements, or nil if
// they can't point to memory.
func (r *region) copied(args ...ssa.Value) *info {
	if len(args) != 2 || !holdsRefs(elem(args[0].Type())) {
		return nil
	}
	var elems info
	r.read(args[1], anyElem, elem(args[0].Type()), &elems)
	return &elems
}

// builtin returns what a builtin call's results may hold and applies its
// effect on memory.
func (r *region) builtin(name string, args []ssa.Value, site *ssa.Call) []result {
	if name == "ssa:wrapnilchk" || types.Unsafe.Scope().Lookup(name) != nil {
		// ssa:wrapnilchk returns its arg; unsafe.String, unsafe.Slice etc.
		// return views of their input.
		return []result{{val: r.of(args[0])}}
	}
	switch name {
	case "append":
		// Result is args[0]'s array or a new one. s[:0:0] has no room, so
		// appending always allocates (that's how slices.Clone copies).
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

// copies reports whether a conversion makes new memory; only unsafe.Pointer
// ones don't.
func copies(c *ssa.Convert) bool {
	return !isUnsafePointer(c.X.Type()) && !isUnsafePointer(c.Type())
}
