package requestlife

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// source is where request data enters a function: a Fiber context, or a call
// that read request memory through one.
type source struct {
	name string // "c" for the context itself, "c.Get" for a call that read from it
	pos  token.Pos
	ctx  bool // the context itself rather than data read from it
}

// taint is what a value, or the contents of an object, may hold.
type taint struct {
	src    *source // the first request source found to reach it
	params uint64  // bit i: data from parameter i of the function being summarized
}

func (t taint) empty() bool { return t.src == nil && t.params == 0 }

func (t *taint) join(u taint) bool {
	changed := false
	if t.src == nil && u.src != nil {
		t.src = u.src
		changed = true
	}
	if p := t.params | u.params; p != t.params {
		t.params = p
		changed = true
	}
	return changed
}

// region is a declared function together with the function literals inside
// it. They are solved as one, so a literal that writes a variable it captured
// changes what the enclosing function later reads from it.
type region struct {
	c      *checker
	root   *ssa.Function
	member map[*ssa.Function]bool
	// alias maps a free variable to the values captured for it, and a
	// parameter of a literal called in the region to the arguments passed.
	alias   map[ssa.Value][]ssa.Value
	vals    map[ssa.Value]taint
	mem     map[ssa.Value]taint // contents of objects other than package-level variables and parameters
	rets    map[*ssa.Function][]result
	sources map[ssa.Value]*source
	funcs   []*ssa.Function
	aliased []ssa.Value // the keys of alias, in the order they were found
	changed bool
}

func newRegion(c *checker, root *ssa.Function) *region {
	r := &region{
		c:       c,
		root:    root,
		member:  map[*ssa.Function]bool{},
		alias:   map[ssa.Value][]ssa.Value{},
		vals:    map[ssa.Value]taint{},
		mem:     map[ssa.Value]taint{},
		rets:    map[*ssa.Function][]result{},
		sources: map[ssa.Value]*source{},
	}
	var add func(fn *ssa.Function)
	add = func(fn *ssa.Function) {
		r.funcs = append(r.funcs, fn)
		r.member[fn] = true
		for _, anon := range fn.AnonFuncs {
			add(anon)
		}
	}
	add(root)
	r.forEachInstr(func(instr ssa.Instruction) {
		switch instr := instr.(type) {
		case *ssa.MakeClosure:
			fn, ok := instr.Fn.(*ssa.Function)
			if !ok {
				return
			}
			for i, b := range instr.Bindings {
				r.addAlias(fn.FreeVars[i], b)
			}
		case ssa.CallInstruction:
			call := instr.Common()
			if callee := call.StaticCallee(); r.member[callee] && len(callee.Params) == len(call.Args) {
				for i, arg := range call.Args {
					r.addAlias(callee.Params[i], arg)
				}
			}
		}
	})
	return r
}

func (r *region) addAlias(v, to ssa.Value) {
	if _, ok := r.alias[v]; !ok {
		r.aliased = append(r.aliased, v)
	}
	r.alias[v] = append(r.alias[v], to)
}

func (r *region) forEachInstr(f func(ssa.Instruction)) {
	for _, fn := range r.funcs {
		for _, b := range fn.Blocks {
			for _, instr := range b.Instrs {
				f(instr)
			}
		}
	}
}

// solve propagates taint until nothing changes. Taint only grows, so this
// terminates.
func (r *region) solve() {
	for r.changed = true; r.changed; {
		r.changed = false
		for _, v := range r.aliased {
			for _, to := range r.alias[v] {
				r.flow(v, r.of(to))
			}
		}
		r.forEachInstr(r.visit)
	}
}

// flow adds t to what v may hold. Values that cannot reference memory, such
// as integers and booleans, are always copies and never carry request data.
func (r *region) flow(v ssa.Value, t taint) {
	if t.empty() || !holdsRefs(v.Type()) {
		return
	}
	cur := r.vals[v]
	if cur.join(t) {
		r.vals[v] = cur
		r.changed = true
	}
}

func (r *region) fill(obj ssa.Value, t taint) {
	if t.empty() {
		return
	}
	cur := r.mem[obj]
	if cur.join(t) {
		r.mem[obj] = cur
		r.changed = true
	}
}

// of returns what the value v itself may hold.
func (r *region) of(v ssa.Value) taint {
	t := r.vals[v]
	if p, ok := v.(*ssa.Parameter); ok && p.Parent() == r.root {
		if i := paramIndex(p); i < 64 {
			t.params |= 1 << i
		}
	}
	if t.src == nil && r.c.fiber.isContext(v.Type()) && !isNil(v) {
		t.src = r.contextSource(v)
	}
	return t
}

// deep returns what v holds together with the contents of the objects it
// points to: storing a pointer to a struct that holds a context leaks the
// context.
func (r *region) deep(v ssa.Value) taint {
	t := r.of(v)
	t.join(r.contents(v))
	return t
}

// contents returns what was stored into the objects v may point to.
func (r *region) contents(v ssa.Value) taint {
	var t taint
	r.roots(v, func(root ssa.Value) { t.join(r.mem[root]) })
	return t
}

// roots calls f with every object v may point into: a package-level variable,
// a local allocation, a parameter, a call result. It looks through field and
// element addresses, loads, conversions and captured variables, so the root
// of cache[k] in a handler is the variable cache, wherever it was declared.
func (r *region) roots(v ssa.Value, f func(ssa.Value)) {
	seen := map[ssa.Value]bool{}
	var walk func(v ssa.Value)
	walk = func(v ssa.Value) {
		if seen[v] {
			return
		}
		seen[v] = true
		if as, ok := r.alias[v]; ok {
			for _, a := range as {
				walk(a)
			}
			return
		}
		switch v := v.(type) {
		case *ssa.FieldAddr:
			walk(v.X)
		case *ssa.IndexAddr:
			walk(v.X)
		case *ssa.Field:
			walk(v.X)
		case *ssa.Index:
			walk(v.X)
		case *ssa.Lookup:
			walk(v.X)
		case *ssa.Slice:
			walk(v.X)
		case *ssa.ChangeType:
			walk(v.X)
		case *ssa.ChangeInterface:
			walk(v.X)
		case *ssa.MakeInterface:
			walk(v.X)
		case *ssa.TypeAssert:
			walk(v.X)
		case *ssa.SliceToArrayPointer:
			walk(v.X)
		case *ssa.Extract:
			walk(v.Tuple)
		case *ssa.UnOp:
			if v.Op == token.MUL {
				walk(v.X)
			}
		case *ssa.Convert:
			if !copies(v) {
				walk(v.X)
			}
		case *ssa.Phi:
			for _, e := range v.Edges {
				walk(e)
			}
		default:
			f(v)
		}
	}
	walk(v)
}

// store records that val may now be inside the objects addr points into.
func (r *region) store(addr ssa.Value, t taint) {
	r.roots(addr, func(root ssa.Value) {
		switch root.(type) {
		case *ssa.Global, *ssa.Parameter:
			// Package-level variables are sinks, and what a function stores
			// through its parameters is judged by its callers.
		default:
			r.fill(root, t)
		}
	})
}

func (r *region) visit(instr ssa.Instruction) {
	switch in := instr.(type) {
	case *ssa.Phi:
		for _, e := range in.Edges {
			r.flow(in, r.of(e))
		}
	case *ssa.UnOp:
		switch in.Op {
		case token.MUL:
			r.flow(in, r.load(in.X, in.Type()))
		case token.ARROW:
			r.flow(in, r.contents(in.X))
		default:
		}
	case *ssa.FieldAddr:
		r.flow(in, r.of(in.X))
	case *ssa.IndexAddr:
		r.flow(in, r.of(in.X))
	case *ssa.Field:
		r.flow(in, r.of(in.X))
	case *ssa.Index:
		r.flow(in, r.of(in.X))
	case *ssa.Slice:
		r.flow(in, r.of(in.X))
	case *ssa.Lookup:
		r.flow(in, r.deep(in.X))
	case *ssa.Range:
		r.flow(in, r.deep(in.X))
	case *ssa.Next:
		r.flow(in, r.of(in.Iter))
	case *ssa.ChangeType:
		r.flow(in, r.of(in.X))
	case *ssa.ChangeInterface:
		r.flow(in, r.of(in.X))
	case *ssa.MakeInterface:
		r.flow(in, r.of(in.X))
	case *ssa.TypeAssert:
		r.flow(in, r.of(in.X))
	case *ssa.SliceToArrayPointer:
		r.flow(in, r.of(in.X))
	case *ssa.Convert:
		if !copies(in) {
			r.flow(in, r.of(in.X))
		}
	case *ssa.Extract:
		if _, isCall := in.Tuple.(*ssa.Call); !isCall {
			r.flow(in, r.of(in.Tuple))
		}
	case *ssa.Select:
		for _, st := range in.States {
			if st.Dir == types.RecvOnly {
				r.flow(in, r.contents(st.Chan))
			}
		}
	case *ssa.MakeClosure:
		for _, b := range in.Bindings {
			r.flow(in, r.deep(b))
		}
	case *ssa.Store:
		r.store(in.Addr, r.deep(in.Val))
	case *ssa.MapUpdate:
		r.store(in.Map, r.deep(in.Key))
		r.store(in.Map, r.deep(in.Value))
	case *ssa.Send:
		r.store(in.Chan, r.deep(in.X))
	case *ssa.Return:
		rets := r.rets[in.Parent()]
		if rets == nil {
			rets = make([]result, len(in.Results))
		}
		for i, res := range in.Results {
			if rets[i].val.join(r.of(res)) || rets[i].held.join(r.contents(res)) {
				r.changed = true
			}
		}
		r.rets[in.Parent()] = rets
	case *ssa.Call:
		r.setResults(in, r.call(in.Common()))
	case *ssa.Go:
		r.call(in.Common())
	case *ssa.Defer:
		r.call(in.Common())
	default:
	}
}

// load returns what reading a value of type typ through addr may yield: what
// was stored there, and, for byte-carrying types, the memory addr points into.
// A pointer or interface read out of a request object (its *App, a user
// value) is not request memory, so only strings, byte slices and containers
// of them inherit the taint of the object they are read from.
func (r *region) load(addr ssa.Value, typ types.Type) taint {
	t := r.contents(addr)
	if holdsBytes(typ) {
		t.join(r.of(addr))
	}
	return t
}

// result is what one result of a call may hold: as its value, and in the
// memory it points to.
type result struct {
	val, held taint
}

// setResults spreads per-result taint over a call's value, or over the
// Extract instructions that take its results apart.
func (r *region) setResults(call *ssa.Call, results []result) {
	for _, res := range results {
		r.fill(call, res.held)
	}
	if len(results) == 0 {
		return
	}
	if _, tuple := call.Type().(*types.Tuple); !tuple {
		r.flow(call, results[0].val)
		return
	}
	for _, ref := range *call.Referrers() {
		if ext, ok := ref.(*ssa.Extract); ok && ext.Index < len(results) {
			r.flow(ext, results[ext.Index].val)
		}
	}
}

// call returns what each result of the call may hold, and records what the
// callee stores into memory its arguments point to.
func (r *region) call(call *ssa.CallCommon) []result {
	if b, ok := call.Value.(*ssa.Builtin); ok {
		return r.builtin(b.Name(), call.Args)
	}
	if fc, ok := r.c.fiber.classify(call); ok {
		return r.fiberResults(call, fc)
	}
	callee := call.StaticCallee()
	if callee == nil {
		return nil
	}
	if r.member[callee] {
		return r.rets[callee]
	}
	s := r.c.summary(callee)
	if s == nil || s.Arity != len(call.Args) {
		return nil
	}
	for _, st := range s.Stores {
		r.store(call.Args[st.Into], r.deep(call.Args[st.From]))
	}
	results := make([]result, len(s.Returns))
	for i := range results {
		results[i].val = r.derive(call, r.argsIn(call, s.Returns[i]))
		if i < len(s.Holds) {
			results[i].held = r.derive(call, r.argsIn(call, s.Holds[i]))
		}
	}
	return results
}

// argsIn returns what the arguments in the parameter set may hold.
func (r *region) argsIn(call *ssa.CallCommon, set uint64) taint {
	var t taint
	for j, arg := range call.Args {
		if set&(1<<j) != 0 {
			t.join(r.deep(arg))
		}
	}
	return t
}

// fiberResults applies the getter table to a call into Fiber's API.
func (r *region) fiberResults(call *ssa.CallCommon, fc fiberCall) []result {
	sig := call.Signature()
	results := make([]result, sig.Results().Len())
	switch {
	case fc.identity:
		if !r.c.immutable && len(results) == 1 && len(call.Args) == 2 {
			results[0].val = r.of(call.Args[1])
		}
	case fc.lifetime == always || (fc.lifetime == unlessImmutable && !r.c.immutable):
		var from taint
		if call.IsInvoke() {
			from = r.of(call.Value)
		}
		for _, arg := range call.Args {
			if r.c.fiber.isContext(arg.Type()) {
				from.join(r.of(arg))
			}
		}
		from = r.derive(call, from)
		for i := range results {
			typ := sig.Results().At(i).Type()
			if isError(typ) || (fc.strings && !isString(typ)) {
				continue
			}
			results[i].val = from
		}
	default:
	}
	return results
}

// derive turns a context flowing into a call's result into data read by that
// call, so the diagnostic names the call that produced it.
func (r *region) derive(call *ssa.CallCommon, t taint) taint {
	if t.src != nil && t.src.ctx {
		name, pos := r.c.callSite(call)
		t.src = &source{name: name, pos: pos}
	}
	return t
}

func (r *region) builtin(name string, args []ssa.Value) []result {
	switch name {
	case "append":
		t := r.deep(args[0])
		if len(args) == 2 && holdsRefs(elem(args[0].Type())) {
			t.join(r.deep(args[1]))
		}
		return []result{{val: t}}
	case "copy":
		if holdsRefs(elem(args[0].Type())) {
			r.store(args[0], r.deep(args[1]))
		}
	case "ssa:wrapnilchk", "String", "StringData", "Slice", "SliceData", "Add": //nolint:usestdlibvars // unsafe.String, not constant.String
		// ssa:wrapnilchk returns its argument; the others are package unsafe's
		// and return views of the memory they are given.
		return []result{{val: r.deep(args[0])}}
	default:
	}
	return nil
}

func (r *region) contextSource(v ssa.Value) *source {
	if s, ok := r.sources[v]; ok {
		return s
	}
	s := &source{name: valueName(v), pos: v.Pos(), ctx: true}
	r.sources[v] = s
	return s
}

// valueName names a context value for a diagnostic: the parameter or
// variable holding it where there is one.
func valueName(v ssa.Value) string {
	switch v := v.(type) {
	case *ssa.Parameter:
		return v.Name()
	case *ssa.FreeVar:
		return v.Name()
	case *ssa.UnOp:
		switch x := v.X.(type) {
		case *ssa.Alloc:
			if x.Comment != "" {
				return x.Comment
			}
		case *ssa.FreeVar:
			return x.Name()
		}
	}
	return "the context"
}

func paramIndex(p *ssa.Parameter) int {
	for i, q := range p.Parent().Params {
		if q == p {
			return i
		}
	}
	return -1
}

func isNil(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.IsNil()
}

// copies reports whether a conversion allocates: string to []byte or []rune
// and back. Conversions through unsafe.Pointer keep pointing at the same
// memory.
func copies(c *ssa.Convert) bool {
	from, to := c.X.Type().Underlying(), c.Type().Underlying()
	if b, ok := from.(*types.Basic); ok && b.Kind() == types.UnsafePointer {
		return false
	}
	if b, ok := to.(*types.Basic); ok && b.Kind() == types.UnsafePointer {
		return false
	}
	return true
}

// holdsRefs reports whether a value of type t can point to memory. Values of
// other types (numbers, booleans, structs of them) are copied on assignment.
func holdsRefs(t types.Type) bool {
	return typeHas(t, map[types.Type]bool{}, func(t types.Type) bool {
		switch t := t.(type) {
		case *types.Basic:
			return t.Info()&types.IsString != 0 || t.Kind() == types.UnsafePointer
		case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
			return true
		}
		return false
	})
}

// holdsBytes reports whether a value of type t can view a byte buffer
// directly, as strings, byte slices and containers of them do, rather than
// through a pointer or an interface.
func holdsBytes(t types.Type) bool {
	return typeHas(t, map[types.Type]bool{}, func(t types.Type) bool {
		switch t := t.(type) {
		case *types.Basic:
			return t.Info()&types.IsString != 0
		case *types.Slice:
			b, ok := t.Elem().Underlying().(*types.Basic)
			return ok && b.Info()&types.IsInteger != 0 && b.Kind() == types.Byte
		}
		return false
	})
}

// typeHas reports whether pred holds for t or for a type t is built from by
// value: the elements of arrays, slices and maps and the fields of structs.
// It does not look behind pointers, channels, functions or interfaces.
func typeHas(t types.Type, seen map[types.Type]bool, pred func(types.Type) bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	u := t.Underlying()
	if pred(u) {
		return true
	}
	switch u := u.(type) {
	case *types.Array:
		return typeHas(u.Elem(), seen, pred)
	case *types.Slice:
		return typeHas(u.Elem(), seen, pred)
	case *types.Map:
		return typeHas(u.Key(), seen, pred) || typeHas(u.Elem(), seen, pred)
	case *types.Struct:
		for i := range u.NumFields() {
			if typeHas(u.Field(i).Type(), seen, pred) {
				return true
			}
		}
	case *types.Tuple:
		for i := range u.Len() {
			if typeHas(u.At(i).Type(), seen, pred) {
				return true
			}
		}
	}
	return false
}

func elem(t types.Type) types.Type {
	if s, ok := t.Underlying().(*types.Slice); ok {
		return s.Elem()
	}
	return types.Typ[types.Invalid]
}

func isError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

func isString(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}
