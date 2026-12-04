// Package requestlife reports Fiber request data that outlives its handler.
// cmd/fiberlint runs it standalone or as a go vet tool.
package requestlife

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"iter"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/ssa"
)

const doc = `report request data that outlives its Fiber handler

Fiber reuses the context and the buffers its getters return once a handler
returns. requestlife reports the context, a getter result such as c.Get or
c.Body, or a string c.Bind() wrote into a struct when it is:

  - stored in a package-level variable, or in memory reachable from one;
  - stored in a variable declared outside the handler;
  - sent on a channel held in either of those;
  - read by a goroutine the handler never waits for;
  - read by a callback that runs after the handler, such as the one
    SendStreamWriter, Hijack or time.AfterFunc takes;
  - passed to a function that does one of the above.

Copies such as string(b), strings.Clone and utils.CopyString end the flow.
Calls through interfaces or function values are not followed. A function
too large to follow is skipped, with a report if it takes a context.

Run with -immutable when the app sets fiber.Config{Immutable: true}.`

// Analyzer reports Fiber request data that outlives its handler.
var Analyzer = newAnalyzer(maxWork)

// newAnalyzer builds a fresh Analyzer that gives up on a function after
// maxWork memory locations, so tests can set flags or the limit freely.
func newAnalyzer(maxWork int) *analysis.Analyzer {
	a := &analysis.Analyzer{
		Name:      "requestlife",
		Doc:       doc,
		URL:       "https://docs.gofiber.io/guide/request-lifetime",
		Requires:  []*analysis.Analyzer{ctrlflow.Analyzer},
		FactTypes: []analysis.Fact{new(summary)},
	}
	immutable := a.Flags.Bool("immutable", false, "the application sets fiber.Config.Immutable, so getters return copies")
	a.Run = func(pass *analysis.Pass) (any, error) { return nil, run(pass, *immutable, maxWork) }
	return a
}

// checker is the per-pass state.
type checker struct {
	pass           *analysis.Pass
	fiber          *fiberTypes
	local          map[*ssa.Function]*summary // nil while being solved
	callExprs      map[token.Pos]*ast.CallExpr
	reported       map[reportKey]bool
	requestCallees map[*ssa.Function]bool            // called from inside a request
	methodBinders  map[*ssa.Function][]*ssa.Function // funcs binding a handler method as a method value
	prog           *ssa.Program
	funcs          []*ssa.Function // includes init and nested literals
	handlers       []ast.Node      // outermost handlers, by position
	maxWork        int
	immutable      bool
	std            bool // standard library package
}

func run(pass *analysis.Pass, immutable bool, maxWork int) error {
	cfgs, ok := pass.ResultOf[ctrlflow.Analyzer].(*ctrlflow.CFGs)
	if !ok {
		return fmt.Errorf("requestlife: no control flow for %s", pass.Pkg.Path())
	}
	c := &checker{
		pass:      pass,
		fiber:     newFiberTypes(pass.Pkg),
		local:     map[*ssa.Function]*summary{},
		reported:  map[reportKey]bool{},
		immutable: immutable,
		maxWork:   maxWork,
		std:       (pass.Module == nil || pass.Module.Path == "") && inStd(pass.Pkg),
	}
	// Build SSA here, not via buildssa: the driver keeps a required analyzer's
	// result until the whole run ends, which costs about a fifth of the memory.
	c.prog = ssa.NewProgram(pass.Fset, 0)
	c.prog.SetNoReturn(cfgs.NoReturn)
	for _, p := range pass.Pkg.Imports() {
		c.prog.CreatePackage(p, nil, nil, true)
	}
	pkg := c.prog.CreatePackage(pass.Pkg, pass.Files, pass.TypesInfo, false)
	pkg.Build()
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			if decl, ok := decl.(*ast.FuncDecl); ok {
				if fn, ok := pass.TypesInfo.Defs[decl.Name].(*types.Func); ok {
					c.funcs = append(c.funcs, withLiterals(c.prog.FuncValue(fn))...)
				}
			}
		}
	}
	// init holds the literals of package-level vars.
	c.funcs = append(c.funcs, withLiterals(pkg.Func("init"))...)
	c.index()
	for _, fn := range c.funcs {
		s := c.summary(fn)
		if obj, ok := fn.Object().(*types.Func); ok && s != nil && !s.empty() {
			pass.ExportObjectFact(obj, s)
		}
	}
	return nil
}

// inStd reports whether a module-less pkg is std: neither it nor anything it
// imports has a dot in its first path element.
func inStd(pkg *types.Package) bool {
	for p := range imports(pkg) {
		if first, _, _ := strings.Cut(p.Path(), "/"); strings.Contains(first, ".") {
			return false
		}
	}
	return true
}

// imports yields pkg and its transitive imports, once each.
func imports(pkg *types.Package) iter.Seq[*types.Package] {
	return func(yield func(*types.Package) bool) {
		seen := map[*types.Package]bool{}
		stack := []*types.Package{pkg}
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if !seen[p] {
				seen[p] = true
				if !yield(p) {
					return
				}
				stack = append(stack, p.Imports()...)
			}
		}
	}
}

// summary returns what fn does with its parameters, or nil if unknown. Local
// functions are solved on first use, others come from facts.
func (c *checker) summary(fn *ssa.Function) *summary {
	if fn.Origin() != nil {
		fn = fn.Origin()
	}
	if s, ok := c.local[fn]; ok {
		return s // nil mid-solve, so recursion stops here
	}
	if fn.Pkg != nil && fn.Pkg.Pkg == c.pass.Pkg {
		if fn.Parent() != nil {
			return nil
		}
		if len(fn.Blocks) == 0 {
			return opaque(fn)
		}
		c.local[fn] = nil
		s := c.summarize(fn)
		c.local[fn] = s
		return s
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return nil
	}
	s := new(summary)
	if !c.pass.ImportObjectFact(obj, s) {
		return nil
	}
	if goroutinesCopy[obj.Pkg().Path()] {
		// Clone first: s shares its slices with the stored fact.
		s.Escapes = slices.DeleteFunc(slices.Clone(s.Escapes), func(e escape) bool { return e.Goroutine })
	}
	return s
}

// summarize reports leaks in fn and its literals and returns fn's summary.
func (c *checker) summarize(fn *ssa.Function) *summary {
	s := &summary{Arity: len(fn.Params)}
	if len(fn.Params) == 0 && c.fiber.ctx == nil {
		return s // neither request nor caller data can reach fn
	}
	r := newRegion(c, fn)
	if !r.solve() {
		if slices.ContainsFunc(r.funcs, c.takesContext) {
			c.pass.Reportf(fn.Pos(), "%s is too large for requestlife to check", fn.Name())
		}
		return nil
	}
	for _, res := range r.rets[fn] {
		s.Returns = append(s.Returns, res.val.params)
		s.Holds = append(s.Holds, r.reach(info{pts: res.val.pts}, nil).params)
	}
	s.Fields = r.fields()
	s.Waits = r.waits()
	s.Unread = r.unread()
	r.sum = s
	r.forEachInstr(r.check)
	return s
}

// opaque summarizes a bodyless func (assembly, or linked from the runtime
// like maps.Clone's clone): any result may hold any parameter.
func opaque(fn *ssa.Function) *summary {
	sig := fn.Signature
	var all params
	for i, p := range fn.Params {
		if holdsRefs(p.Type()) {
			all = all.with(i)
		}
	}
	s := &summary{Arity: len(fn.Params)}
	for i := range sig.Results().Len() {
		var from params
		if holdsRefs(sig.Results().At(i).Type()) {
			from = all
		}
		s.Returns = append(s.Returns, from)
		s.Holds = append(s.Holds, from)
	}
	return s
}

// check reports what escapes through instr and records escaping params in r.sum.
func (r *region) check(instr ssa.Instruction) {
	switch in := instr.(type) {
	case *ssa.Store:
		r.checkStore(in, in.Addr, path{}, r.of(in.Val), "")
	case *ssa.MapUpdate:
		if !r.deletedOnReturn(in) {
			val := r.of(in.Key)
			val.join(r.of(in.Value))
			r.checkStore(in, in.Map, anyElem, val, "")
		}
	case *ssa.Send:
		r.checkStore(in, in.Chan, anyElem, r.of(in.X), "")
	case *ssa.Select:
		for _, st := range in.States {
			if st.Dir == types.SendOnly {
				r.checkStore(in, st.Chan, anyElem, r.of(st.Send), "")
			}
		}
	case *ssa.Go:
		if inputs := append([]ssa.Value{in.Call.Value}, in.Call.Args...); !r.joined(in, inputs) {
			t := r.readByCall(&in.Call)
			if t.params != 0 && r.returns(inputs) {
				t.srcs = nil // the caller can wait on the result, so it decides
			}
			r.leak(in, t, escape{How: "read by a goroutine that is never waited for", Goroutine: true}, "")
		}
		r.checkCall(in)
	case *ssa.MakeClosure:
		r.checkBoundHandler(in)
	case ssa.CallInstruction:
		r.checkCall(in)
	}
}

// returns reports whether the root returns something a goroutine with these
// inputs works on, like the channel it sends its result on.
func (r *region) returns(inputs []ssa.Value) bool {
	shared := r.objects(inputs...)
	for _, b := range r.root.Blocks {
		if ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok && overlap(r.objects(ret.Results...), shared) {
			return true
		}
	}
	return false
}

// deletedOnReturn reports whether update's function deletes the key it sets
// in a defer, like an in-flight registry, so the entry only lives for the
// request. The delete can be deferred directly, sit in a deferred literal, or
// live in a local helper like unregister(id) that deletes its param from the
// same global map.
func (r *region) deletedOnReturn(update *ssa.MapUpdate) bool {
	target := r.objects(update.Map)
	key := keyOf(update.Key, nil)
	deletes := func(call *ssa.CallCommon, closure *ssa.MakeClosure) bool {
		return isDelete(call) && keyOf(call.Args[1], closure) == key && overlap(r.objects(call.Args[0]), target)
	}
	global := loadedGlobal(update.Map)
	helperDeletes := func(call *ssa.CallCommon) bool {
		fn := call.StaticCallee()
		if global == nil || fn == nil || fn.Pkg != update.Parent().Pkg {
			return false
		}
		for instr := range instrs(fn) {
			c, ok := instr.(*ssa.Call)
			if !ok || !isDelete(&c.Call) || loadedGlobal(c.Call.Args[0]) != global {
				continue
			}
			if p, ok := c.Call.Args[1].(*ssa.Parameter); ok && p.Parent() == fn && keyOf(call.Args[slices.Index(fn.Params, p)], nil) == key {
				return true
			}
		}
		return false
	}
	for instr := range instrs(update.Parent()) {
		d, ok := instr.(*ssa.Defer)
		if !ok {
			continue
		}
		if deletes(&d.Call, nil) || helperDeletes(&d.Call) {
			return true
		}
		fn := r.literal(d.Call.Value)
		closure, ok := d.Call.Value.(*ssa.MakeClosure)
		if fn == nil || !ok {
			continue
		}
		for in := range instrs(fn) {
			if c, ok := in.(*ssa.Call); ok && deletes(&c.Call, closure) {
				return true
			}
		}
	}
	return false
}

func isDelete(call *ssa.CallCommon) bool {
	b, ok := call.Value.(*ssa.Builtin)
	return ok && b.Name() == "delete"
}

// loadedGlobal returns the package-level variable v is loaded from, or nil.
func loadedGlobal(v ssa.Value) *ssa.Global {
	if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
		if g, ok := u.X.(*ssa.Global); ok {
			return g
		}
	}
	return nil
}

// mapKey is a map key: a value, or whatever is loaded from a variable.
type mapKey struct {
	v    ssa.Value
	load bool
}

// keyOf returns the key v stands for, mapping closure's free vars to their
// bindings when closure is set.
func keyOf(v ssa.Value, closure *ssa.MakeClosure) mapKey {
	k := mapKey{v: v}
	if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
		k = mapKey{v: u.X, load: true}
	}
	if fv, ok := k.v.(*ssa.FreeVar); ok && closure != nil {
		k.v = closure.Bindings[slices.Index(fv.Parent().FreeVars, fv)]
	}
	return k
}

// checkStore reports val if storing it at addr+step puts it in a global or in
// an object shared across requests. Stores through a parameter go into r.sum
// for the caller to judge. via names the storing callee, if it isn't instr.
func (r *region) checkStore(instr ssa.Instruction, addr ssa.Value, step path, val info, via string) {
	t := r.reach(val, r.c.handlerOf(instr.Parent()))
	if t.empty() {
		return
	}
	verb := "stored in"
	if sends(addr.Type(), step) {
		verb = "sent on a channel in"
	}
	var global, outside string
	for _, l := range sortedLocs(r.of(addr).pts) {
		switch obj := l.obj.(type) {
		case *ssa.Global:
			// std writes its own globals only to steer escape analysis,
			// behind flags that are never set (reflect, internal/abi).
			if global == "" && !r.c.std {
				global = obj.Name()
				if obj.Pkg.Pkg != r.c.pass.Pkg {
					global = obj.Pkg.Pkg.Name() + "." + global
				}
			}
		case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeChan, *ssa.Parameter:
			if p, ok := obj.(*ssa.Parameter); ok && p.Parent() == r.root {
				for j := range t.params.all() {
					if e := (storeEdge{Into: slices.Index(r.root.Params, p), From: j, Path: l.path.then(step)}); !slices.Contains(r.sum.Stores, e) {
						r.sum.Stores = append(r.sum.Stores, e)
					}
				}
			}
			if outside == "" && (r.c.sharedAcrossRequests(instr.Parent(), obj.Parent()) || r.c.sharedReceiver(obj)) {
				outside = outsideHow(verb, obj)
			}
		}
	}
	switch {
	case global != "":
		r.leak(instr, t, escape{How: fmt.Sprintf("%s package-level variable %s", verb, global)}, via)
	case outside != "":
		r.leak(instr, t, escape{How: outside}, via)
	}
}

// checkCall reports request data a call leaks, via a Fiber callback that runs
// after the handler or via the callee's summary.
func (r *region) checkCall(instr ssa.CallInstruction) {
	call := instr.Common()
	if fc, ok := r.c.fiber.classify(call); ok {
		switch name := calleeName(call); name {
		case "SendStreamWriter", "Hijack":
			r.leakCallback(instr, name, false)
		}
		if t := r.bound(call, fc); !t.empty() {
			r.checkStore(instr, call.Args[len(call.Args)-1], path{}, info{taint: t}, "")
		}
		return
	}
	if b, ok := call.Value.(*ssa.Builtin); ok {
		if elems := r.copied(call.Args...); elems != nil && b.Name() == "copy" {
			r.checkStore(instr, call.Args[0], anyElem, *elems, "")
		}
		return
	}
	if r.member[call.StaticCallee()] {
		return
	}
	if callee := call.StaticCallee(); callee != nil && callbacks[funcID(callee)] {
		name := funcID(callee)[1]
		if !strings.Contains(name, ".") {
			name = callee.Object().Pkg().Name() + "." + name
		}
		if !r.joined(instr, call.Args) {
			r.leakCallback(instr, name, true)
		}
		return
	}
	if callee := call.StaticCallee(); callee != nil && funcID(callee) == [2]string{fiberPath, "State.Set"} {
		// State lives as long as the app, and summaries don't follow its sync.Map.
		t := r.reachValue(call.Args[1])
		t.join(r.reachValue(call.Args[2]))
		r.leak(instr, t, escape{How: "stored in the app's State, which every request shares"}, "")
		return
	}
	sum := r.calleeSummary(call)
	if sum == nil {
		return
	}
	name, _ := r.c.callSite(call)
	for _, st := range sum.Stores {
		r.checkStore(instr, call.Args[st.Into], st.Path, r.of(call.Args[st.From]), name)
	}
	for _, e := range sum.Escapes {
		arg := call.Args[e.Param]
		var t taint
		switch {
		case !e.Goroutine:
			t = r.reachValue(arg)
		case !r.joined(instr, call.Args):
			t = r.readByFunc(arg)
		}
		r.leak(instr, t, e, name)
	}
}

// leakCallback reports what call's callback, its last arg, reads when it runs
// after the handler.
func (r *region) leakCallback(instr ssa.CallInstruction, name string, goroutine bool) {
	args := instr.Common().Args
	how := fmt.Sprintf("read by the %s callback, which runs after the handler returns", name)
	r.leak(instr, r.readByFunc(args[len(args)-1]), escape{How: how, Goroutine: goroutine}, "")
}

const fasthttpPath = "github.com/valyala/fasthttp"

// callbacks are the non-Fiber funcs, keyed by funcID, whose callback runs after
// the handler returns. Stopping an AfterFunc timer counts as waiting for it.
var callbacks = map[[2]string]bool{
	{fasthttpPath, "RequestCtx.Hijack"}:              true,
	{fasthttpPath, "RequestCtx.SetBodyStreamWriter"}: true,
	{fasthttpPath, "Response.SetBodyStreamWriter"}:   true,
	{"time", "AfterFunc"}:                            true,
}

// calleeName returns the called function or method name, or "" for a func
// value.
func calleeName(call *ssa.CallCommon) string {
	if call.IsInvoke() {
		return call.Method.Name()
	}
	if fn := call.StaticCallee(); fn != nil {
		return fn.Name()
	}
	return ""
}

// funcID returns fn's package path and name, prefixed by the receiver type
// for methods: "RequestCtx.Hijack".
func funcID(fn *ssa.Function) [2]string {
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil {
		return [2]string{}
	}
	name := obj.Name()
	if r := obj.Signature().Recv(); r != nil {
		t := r.Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if named, ok := types.Unalias(t).(*types.Named); ok {
			name = named.Obj().Name() + "." + name
		}
	}
	return [2]string{obj.Pkg().Path(), name}
}

// calleeSummary returns the static callee's summary, or nil if there is none
// or its arity doesn't match the call.
func (r *region) calleeSummary(call *ssa.CallCommon) *summary {
	callee := call.StaticCallee()
	if callee == nil {
		return nil
	}
	if s := r.c.summary(callee); s != nil && s.Arity == len(call.Args) {
		return s
	}
	return nil
}

// leak reports t at instr if it holds data from instr's own handler, otherwise
// it records t's params as escaping in r.sum. via names the callee it leaks
// through.
func (r *region) leak(instr ssa.Instruction, t taint, e escape, via string) {
	var src *source
	for _, s := range t.srcs {
		if readIn(r.c.handlerOf(instr.Parent()), s) && s.better(src) {
			src = s
		}
	}
	if src != nil {
		pos := instr.Pos()
		if call, ok := instr.(ssa.CallInstruction); ok && pos == call.Common().Pos() {
			_, pos = r.c.callSite(call.Common()) // the call's start, not its "("
		}
		r.c.report(pos, src, e.How, via)
		return
	}
	for j := range t.params.all() {
		// std only starts goroutines on a context.Context to watch it
		// (context.WithCancel, database/sql).
		if e.Goroutine && r.c.std && isStdContext(r.root.Params[j].Type()) {
			continue
		}
		e.Param = j
		if !slices.ContainsFunc(r.sum.Escapes, func(old escape) bool { return old.Param == j && old.Goroutine == e.Goroutine }) {
			r.sum.Escapes = append(r.sum.Escapes, e)
		}
	}
}

// sends reports whether storing at step from a t lands in a channel: t is one,
// or step leads into one.
func sends(t types.Type, step path) bool {
	if _, ok := t.Underlying().(*types.Chan); ok {
		return true
	}
	t = pointee(t)
	for _, st := range step.steps() {
		if t == nil {
			return false
		}
		if _, ok := t.Underlying().(*types.Chan); ok {
			return true
		}
		t, _ = stepType(t, st)
	}
	return false
}

// outsideHow describes a write to obj, made outside the handler, by its
// variable name when it has one.
func outsideHow(verb string, obj ssa.Value) string {
	switch obj := obj.(type) {
	case *ssa.Parameter:
		if isReceiver(obj) {
			return fmt.Sprintf("%s receiver %s, which every request shares", verb, obj.Name())
		}
		return fmt.Sprintf("%s %s, declared outside the handler", verb, obj.Name())
	case *ssa.Alloc:
		if name, ok := varName(obj); ok {
			return fmt.Sprintf("%s %s, declared outside the handler", verb, name)
		}
	}
	if name, ok := heldIn(obj); ok {
		return fmt.Sprintf("%s %s, declared outside the handler", verb, name)
	}
	if _, ok := obj.(*ssa.MakeChan); ok {
		return "sent on a channel created outside the handler"
	}
	return verb + " a value created outside the handler"
}

// heldIn returns the variable holding obj (m in m := map[string]int{}): one
// obj is stored in, or the name a closure captures it as.
func heldIn(obj ssa.Value) (string, bool) {
	for _, ref := range *obj.Referrers() {
		switch ref := ref.(type) {
		case *ssa.Store:
			if a, ok := ref.Addr.(*ssa.Alloc); ok && ref.Val == obj {
				return varName(a)
			}
		case *ssa.Slice: // make([]T, n) with a constant n slices an array
			if ref.X == obj {
				return heldIn(ref)
			}
		case *ssa.MakeClosure:
			if fn, ok := ref.Fn.(*ssa.Function); ok {
				if i := slices.Index(ref.Bindings, obj); i >= 0 {
					return fn.FreeVars[i].Name(), true
				}
			}
		}
	}
	return "", false
}

// varName returns the variable a allocates, or false for a composite literal
// or a slice's backing array.
func varName(a *ssa.Alloc) (string, bool) {
	scope := a.Parent().Pkg.Pkg.Scope().Innermost(a.Pos())
	if scope == nil {
		return "", false
	}
	_, obj := scope.LookupParent(a.Comment, token.NoPos)
	v, ok := obj.(*types.Var)
	return a.Comment, ok && v.Pos() == a.Pos()
}

// sharedAcrossRequests reports whether an object made in decl and written in
// fn is shared by all of fn's requests: fn runs in a request, decl doesn't and
// isn't called from one.
func (c *checker) sharedAcrossRequests(fn, decl *ssa.Function) bool {
	if c.handlerOf(fn) == nil || c.handlerOf(decl) != nil {
		return false
	}
	for ; decl != nil; decl = decl.Parent() {
		if c.requestCallees[decl] {
			return false
		}
	}
	return true
}

// sharedReceiver reports whether obj is the receiver of a handler bound as a
// method value outside any request, app.Get("/", h.Show), so one receiver
// serves every request.
func (c *checker) sharedReceiver(obj ssa.Value) bool {
	p, ok := obj.(*ssa.Parameter)
	outside := func(fn *ssa.Function) bool { return !c.requestCallees[fn] }
	return ok && isReceiver(p) && slices.ContainsFunc(c.methodBinders[p.Parent()], outside)
}

// boundHandler returns the func(fiber.Ctx) error method instr binds as a
// method value, or nil.
func (c *checker) boundHandler(instr ssa.Instruction) *ssa.Function {
	mc, ok := instr.(*ssa.MakeClosure)
	if !ok || len(mc.Bindings) != 1 {
		return nil
	}
	wrapper, ok := mc.Fn.(*ssa.Function)
	if !ok || wrapper.Synthetic == "" {
		return nil
	}
	m, ok := wrapper.Object().(*types.Func)
	if !ok {
		return nil
	}
	sig := m.Signature()
	if sig.Recv() == nil || sig.Params().Len() != 1 || !c.fiber.isContext(sig.Params().At(0).Type()) ||
		sig.Results().Len() != 1 || !isError(sig.Results().At(0).Type()) {
		return nil
	}
	return c.prog.FuncValue(m.Origin()) // nil for generic method instances
}

// checkBoundHandler reports another package's handler method, bound here as a
// method value outside a request, that stores context data in its receiver.
func (r *region) checkBoundHandler(mc *ssa.MakeClosure) {
	m := r.c.boundHandler(mc)
	if m == nil || m.Pkg == nil || m.Pkg.Pkg == r.c.pass.Pkg || r.c.handlerOf(mc.Parent()) != nil || r.c.requestCallees[mc.Parent()] {
		return
	}
	s := r.c.summary(m)
	if s == nil || !slices.ContainsFunc(s.Stores, func(st storeEdge) bool { return st.Into == 0 && st.From == 1 }) {
		return
	}
	src := &source{name: m.Pkg.Pkg.Name() + "." + funcID(m)[1], pos: m.Pos(), kind: handlerSource}
	r.c.report(mc.Pos(), src, "stored in its receiver, which every request shares", "")
}

func isReceiver(p *ssa.Parameter) bool {
	return p.Parent().Signature.Recv() != nil && p.Parent().Params[0] == p
}

// index records call expressions by their "(", the functions called inside a
// request, and the non-request functions binding each handler method value.
func (c *checker) index() {
	c.callExprs = map[token.Pos]*ast.CallExpr{}
	for _, f := range c.pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				c.callExprs[ce.Lparen] = ce
			}
			return true
		})
	}
	c.requestCallees = map[*ssa.Function]bool{}
	c.methodBinders = map[*ssa.Function][]*ssa.Function{}
	for _, fn := range c.funcs {
		if h := c.handlerOf(fn); h != nil && h == fn.Syntax() {
			c.handlers = append(c.handlers, h)
		}
		inRequest := c.handlerOf(fn) != nil
		for instr := range instrs(fn) {
			if call, ok := instr.(ssa.CallInstruction); ok && inRequest && call.Common().StaticCallee() != nil {
				c.requestCallees[call.Common().StaticCallee()] = true
			} else if m := c.boundHandler(instr); m != nil && m.Pkg == fn.Pkg && !inRequest {
				c.methodBinders[m] = append(c.methodBinders[m], fn)
			}
		}
	}
	slices.SortFunc(c.handlers, func(a, b ast.Node) int { return cmp.Compare(a.Pos(), b.Pos()) })
}

// report reports src escaping at pos, once per line. via names the callee it
// escapes through, if any.
func (c *checker) report(pos token.Pos, src *source, how, via string) {
	p := c.pass.Fset.Position(pos)
	key := reportKey{file: p.Filename, line: p.Line, src: src.pos}
	if c.reported[key] {
		return
	}
	c.reported[key] = true
	kind := src.kind
	if kind == parsedSource {
		kind = resultSource // only the lifetime differs
	}
	ph := phrases[kind]
	subject := fmt.Sprintf(ph.subject, src.name)
	if via != "" {
		if src.kind == contextSource {
			subject = "data from " + subject // the summary doesn't say which data
		}
		how = fmt.Sprintf("passed to %s, where it is %s", via, how)
	}
	c.pass.Report(analysis.Diagnostic{
		Pos:     pos,
		Message: subject + " outlives the request: " + how,
		Related: []analysis.RelatedInformation{{Pos: src.pos, Message: fmt.Sprintf(ph.related, src.name)}},
	})
}

// phrases holds, per source kind, the diagnostic's subject and related
// message; %s is the source name.
var phrases = [...]struct{ subject, related string }{
	contextSource: {"context %s", "%s is reused for another request once the handler returns"},
	resultSource:  {"%s result", "%s returns memory Fiber reuses after the handler"},
	boundSource:   {"data bound by %s", "%s binds strings that point into the request"},
	handlerSource: {"data from the context of handler %s", "%s stores data from its context in its receiver"},
	helperSource:  {"%s result", "%s returns request data"},
}

// reportKey dedupes reports per source and line, since the call on an
// assignment's right side can leak the same value again.
type reportKey struct {
	file string
	line int
	src  token.Pos
}

// handlerOf returns the syntax of the outermost function around fn that takes
// a Fiber context, or nil.
func (c *checker) handlerOf(fn *ssa.Function) ast.Node {
	var handler ast.Node
	for ; fn != nil; fn = fn.Parent() {
		if c.takesContext(fn) && fn.Syntax() != nil {
			handler = fn.Syntax()
		}
	}
	return handler
}

// readIn reports whether src was read inside handler.
func readIn(handler ast.Node, src *source) bool {
	return handler != nil && handler.Pos() <= src.pos && src.pos < handler.End()
}

// takesContext reports whether fn has a Fiber context parameter.
func (c *checker) takesContext(fn *ssa.Function) bool {
	return slices.ContainsFunc(fn.Params, func(p *ssa.Parameter) bool { return c.fiber.isContext(p.Type()) })
}

// callSite returns the callee as written ("c.Get") and where the call starts.
func (c *checker) callSite(call *ssa.CallCommon) (string, token.Pos) {
	if ce, ok := c.callExprs[call.Pos()]; ok {
		return types.ExprString(ce.Fun), ce.Pos()
	}
	return calleeName(call), call.Pos()
}
