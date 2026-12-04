// Package requestlife defines an Analyzer that reports Fiber request data
// that outlives the handler it was read in. The cmd/fiberlint command runs it
// on its own or as a go vet tool.
//
// See https://docs.gofiber.io/guide/request-lifetime for what it reports.
package requestlife

import (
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

// newAnalyzer returns a fresh Analyzer that gives up on a function after
// looking at maxWork memory locations, so a test can set its flags or its
// limit without touching Analyzer.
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

// checker holds the state of one pass.
type checker struct {
	pass           *analysis.Pass
	fiber          *fiberTypes
	local          map[*ssa.Function]*summary // summaries of this package's functions, nil while one is being solved
	callExprs      map[token.Pos]*ast.CallExpr
	reported       map[reportKey]bool
	requestCallees map[*ssa.Function]bool            // functions called from inside a request
	methodBinders  map[*ssa.Function][]*ssa.Function // the functions binding a handler method as a method value
	prog           *ssa.Program
	funcs          []*ssa.Function // the package's functions, init and the literals inside them
	maxWork        int             // see the maxWork constant
	immutable      bool
	std            bool // the package is part of the standard library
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
	// The SSA is built here rather than taken from buildssa, so it goes away
	// with the pass: the driver keeps the result of a required analyzer until
	// the whole run ends, which costs about a fifth of the memory.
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
	// init holds the function literals of package-level variables.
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

// inStd reports whether pkg, which is in no module, is part of the standard
// library: its path, and those of all the packages it imports, have no dot in
// their first element.
func inStd(pkg *types.Package) bool {
	for p := range imports(pkg) {
		if first, _, _ := strings.Cut(p.Path(), "/"); strings.Contains(first, ".") {
			return false
		}
	}
	return true
}

// imports yields pkg and the packages it imports, directly or not, once each.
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

// summary returns what fn does with its parameters, or nil when it is not
// known. Functions of this package are solved on first use, others come from
// their facts.
func (c *checker) summary(fn *ssa.Function) *summary {
	if fn.Origin() != nil {
		fn = fn.Origin()
	}
	if s, ok := c.local[fn]; ok {
		return s // nil while fn is being solved, so recursion is not followed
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
		// A copy, as the fact shares its slices with s.
		s.Escapes = slices.DeleteFunc(slices.Clone(s.Escapes), func(e escape) bool { return e.Goroutine })
	}
	return s
}

// summarize reports the request data that escapes fn and its literals, and
// returns fn's summary.
func (c *checker) summarize(fn *ssa.Function) *summary {
	s := &summary{Arity: len(fn.Params)}
	if len(fn.Params) == 0 && c.fiber.ctx == nil {
		return s // no request data and no caller's data can reach fn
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

// opaque returns the summary of a function declared without a body, written
// in assembly or linked from the runtime, like the clone maps.Clone calls:
// each result may hold what any parameter does.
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

// check reports the request data that escapes through instr, and records in
// r.sum the parameters that do.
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
		if !r.joined(in, append([]ssa.Value{in.Call.Value}, in.Call.Args...)) {
			r.leak(in, r.readByCall(&in.Call), escape{How: "read by a goroutine that is never waited for", Goroutine: true}, "")
		}
		r.checkCall(in)
	case *ssa.MakeClosure:
		r.checkBoundHandler(in)
	case ssa.CallInstruction:
		r.checkCall(in)
	}
}

// deletedOnReturn reports whether the function running update deletes the key
// it sets in a deferred call, as an in-flight registry does, so the entry only
// stays in the map while the request runs. The delete is the deferred call
// itself, in a deferred literal, or in a function of this package that
// deletes its parameter from the same package-level map, as unregister(id).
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

// mapKey is a key a map is indexed with: a value, or what is loaded from a
// variable.
type mapKey struct {
	v    ssa.Value
	load bool
}

// keyOf returns the key v stands for, seen from outside the closure whose
// captured variables are bound by closure, if any.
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

// checkStore reports val if storing it at addr, extended by step, puts it
// in memory that outlives the request: a package-level variable, or an object
// shared across requests. A store into memory a parameter points to is
// recorded in r.sum for the caller to judge. via names the callee that
// stores, if it is not instr itself.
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
			// The standard library keeps values in its own variables only to
			// steer escape analysis, behind flags that are never set, as
			// reflect and internal/abi do.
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

// checkCall reports request data a call lets escape: through a Fiber callback
// that runs after the handler, or through a callee whose summary says so.
func (r *region) checkCall(instr ssa.CallInstruction) {
	call := instr.Common()
	if fc, ok := r.c.fiber.classify(call); ok {
		switch name := calleeName(call); name {
		case "SendStreamWriter", "Hijack":
			how := fmt.Sprintf("read by the %s callback, which runs after the handler returns", name)
			r.leak(instr, r.readByFunc(call.Args[len(call.Args)-1]), escape{How: how}, "")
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
		how := fmt.Sprintf("read by the %s callback, which runs after the handler returns", name)
		if !r.joined(instr, call.Args) {
			r.leak(instr, r.readByFunc(call.Args[len(call.Args)-1]), escape{How: how, Goroutine: true}, "")
		}
		return
	}
	if callee := call.StaticCallee(); callee != nil && funcID(callee) == [2]string{fiberPath, "State.Set"} {
		// The state lives as long as the app; it keeps values in a sync.Map, which
		// summaries do not follow.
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

const fasthttpPath = "github.com/valyala/fasthttp"

// callbacks lists, as funcID gives them, the functions outside Fiber that take
// a callback to run after the handler returns, as Fiber's own SendStreamWriter
// and Hijack do. Stopping the timer time.AfterFunc returns counts as waiting
// for it.
var callbacks = map[[2]string]bool{
	{fasthttpPath, "RequestCtx.Hijack"}:              true,
	{fasthttpPath, "RequestCtx.SetBodyStreamWriter"}: true,
	{fasthttpPath, "Response.SetBodyStreamWriter"}:   true,
	{"time", "AfterFunc"}:                            true,
}

// funcID returns the package path of fn and its name, after its receiver's
// type name for a method: "RequestCtx.Hijack".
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

// calleeSummary returns the summary of call's static callee, or nil when it
// has none or its arity does not match the call.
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

// leak reports t at instr when it holds request data of the handler instr
// runs in, and otherwise records its parameters as escaping in r.sum. via
// names the callee it escapes through.
func (r *region) leak(instr ssa.Instruction, t taint, e escape, via string) {
	if t.src != nil && readIn(r.c.handlerOf(instr.Parent()), t.src) {
		pos := instr.Pos()
		if call, ok := instr.(ssa.CallInstruction); ok && pos == call.Common().Pos() {
			_, pos = r.c.callSite(call.Common()) // the start of the call, not its "("
		}
		r.c.report(pos, t.src, e.How, via)
		return
	}
	for j := range t.params.all() {
		// The standard library starts goroutines on a context.Context only
		// to watch it, as context.WithCancel and database/sql do.
		if e.Goroutine && r.c.std && isStdContext(r.root.Params[j].Type()) {
			continue
		}
		e.Param = j
		if !slices.ContainsFunc(r.sum.Escapes, func(old escape) bool { return old.Param == j && old.Goroutine == e.Goroutine }) {
			r.sum.Escapes = append(r.sum.Escapes, e)
		}
	}
}

// sends reports whether a store at step from a value of type t puts the value
// in a channel: t is one, or step leads into one.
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

// outsideHow describes a write to obj, created outside the handler, by
// its variable name if it has one.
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

// heldIn returns the name of the variable holding obj, as m does after
// m := map[string]int{}, if there is one: a variable obj is stored in, or one
// a closure captures it as.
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

// varName returns the name of the variable a allocates, if it allocates one
// rather than a composite literal or the array of a slice.
func varName(a *ssa.Alloc) (string, bool) {
	scope := a.Parent().Pkg.Pkg.Scope().Innermost(a.Pos())
	if scope == nil {
		return "", false
	}
	_, obj := scope.LookupParent(a.Comment, token.NoPos)
	v, ok := obj.(*types.Var)
	return a.Comment, ok && v.Pos() == a.Pos()
}

// sharedAcrossRequests reports whether an object created in decl and written
// in fn is shared by every request fn serves: fn runs in a request, and decl
// neither runs in one nor is called from one.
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

// sharedReceiver reports whether obj is the receiver of a handler method this
// package binds as a method value, app.Get("/", h.Show), in a function no
// request runs or calls: one receiver then serves every request.
func (c *checker) sharedReceiver(obj ssa.Value) bool {
	p, ok := obj.(*ssa.Parameter)
	outside := func(fn *ssa.Function) bool { return !c.requestCallees[fn] }
	return ok && isReceiver(p) && slices.ContainsFunc(c.methodBinders[p.Parent()], outside)
}

// boundHandler returns the handler method, func(fiber.Ctx) error, that instr
// binds to its receiver as a method value, or nil.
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
	return c.prog.FuncValue(m.Origin()) // nil for an instance of a generic method
}

// checkBoundHandler reports a handler method of another package, registered
// here as a method value outside a request, that stores data from its context
// into its receiver.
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

// index records the call expressions by the position of
// their "(", the functions called from inside a request, and the functions
// outside one that bind each handler method as a method value.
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
		inRequest := c.handlerOf(fn) != nil
		for instr := range instrs(fn) {
			if call, ok := instr.(ssa.CallInstruction); ok && inRequest && call.Common().StaticCallee() != nil {
				c.requestCallees[call.Common().StaticCallee()] = true
			} else if m := c.boundHandler(instr); m != nil && m.Pkg == fn.Pkg && !inRequest {
				c.methodBinders[m] = append(c.methodBinders[m], fn)
			}
		}
	}
}

// report reports src escaping at pos, as how says, once per line. via names
// the callee it escapes through, if any.
func (c *checker) report(pos token.Pos, src *source, how, via string) {
	p := c.pass.Fset.Position(pos)
	key := reportKey{file: p.Filename, line: p.Line, src: src.pos}
	if c.reported[key] {
		return
	}
	c.reported[key] = true
	ph := phrases[src.kind]
	subject := fmt.Sprintf(ph.subject, src.name)
	if via != "" {
		if src.kind == contextSource {
			subject = "data from " + subject // the callee's summary does not say which
		}
		how = fmt.Sprintf("passed to %s, where it is %s", via, how)
	}
	c.pass.Report(analysis.Diagnostic{
		Pos:     pos,
		Message: subject + " outlives the request: " + how,
		Related: []analysis.RelatedInformation{{Pos: src.pos, Message: fmt.Sprintf(ph.related, src.name)}},
	})
}

const resultOf = "%s result"

// phrases gives, for each kind of source, what a diagnostic calls the data and
// what its related information says about the source, named by %s.
var phrases = [...]struct{ subject, related string }{
	contextSource: {"context %s", "%s is reused for another request once the handler returns"},
	resultSource:  {resultOf, "%s returns memory Fiber reuses after the handler"},
	parsedSource:  {resultOf, "%s returns memory Fiber reuses after the handler"},
	boundSource:   {"data bound by %s", "%s binds strings that point into the request"},
	handlerSource: {"data from the context of handler %s", "%s stores data from its context in its receiver"},
	helperSource:  {resultOf, "%s returns request data"},
}

// reportKey identifies a report. A source is reported once per line, as the
// call on the right of an assignment can let the same value escape too.
type reportKey struct {
	file string
	line int
	src  token.Pos
}

// handlerOf returns the syntax of the handler fn runs in, the outermost
// function around it that takes a Fiber context, or nil.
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

// callSite returns the callee as written ("c.Get", "helpers.Remember") and
// the position the call starts at.
func (c *checker) callSite(call *ssa.CallCommon) (string, token.Pos) {
	if ce, ok := c.callExprs[call.Pos()]; ok {
		return types.ExprString(ce.Fun), ce.Pos()
	}
	return calleeName(call), call.Pos()
}
