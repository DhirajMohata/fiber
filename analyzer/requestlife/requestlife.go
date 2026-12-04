// Package requestlife defines an Analyzer that reports Fiber request data
// that outlives the handler it was read in.
//
// # Analyzer requestlife
//
// requestlife: report request data that outlives its Fiber handler
//
// Fiber reuses the context, and the buffers its getters return views of, as
// soon as a handler returns. A header from c.Get, a route parameter from
// c.Params or the context itself that is still referenced afterwards reads
// another request's data, or garbage. The analyzer reports the places where
// such a value provably escapes the handler:
//
//   - stored in a package-level variable, or in memory reachable from one;
//   - stored in a variable declared outside the handler, such as a local of
//     the middleware constructor the handler closes over;
//   - sent on a channel held in either of those;
//   - used by a goroutine the handler never waits for;
//   - used by the callback of SendStreamWriter, which runs after the handler;
//   - passed to a function that does one of the above, in this package or
//     another one.
//
// Copies end the request's ownership: string(b), []byte(s), strings.Clone,
// bytes.Clone, utils.CopyString and anything else whose body copies. Calls
// whose effect cannot be seen, through interfaces or function values, are
// assumed not to leak, so every report is a real path from a getter to a
// long-lived location.
//
// Set -immutable when the application runs with fiber.Config{Immutable: true}.
// The getters then return copies, so only the context itself and the objects
// it hands out (c.Request(), c.Response(), c.Res().Body(), ...) are tracked.
package requestlife

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

const doc = `report request data that outlives its Fiber handler

Fiber reuses the context, and the buffers its getters return views of, as
soon as a handler returns. requestlife reports request data (the context
itself, or a value from a getter such as c.Get, c.Params or c.Body) that
provably escapes the handler: stored in a package-level variable or in a
variable declared outside the handler, sent on such a channel, used by a
goroutine the handler never waits for, or passed to a function that does
one of those. Copy the value first (strings.Clone, utils.CopyString) or
run the application with Config.Immutable and the -immutable flag.`

// Analyzer reports Fiber request data that outlives its handler.
var Analyzer = newAnalyzer()

func newAnalyzer() *analysis.Analyzer {
	a := &analysis.Analyzer{
		Name:      "requestlife",
		Doc:       doc,
		URL:       "https://docs.gofiber.io/guide/request-lifetime",
		Requires:  []*analysis.Analyzer{buildssa.Analyzer},
		FactTypes: []analysis.Fact{new(summary)},
	}
	immutable := a.Flags.Bool("immutable", false, "the application sets fiber.Config.Immutable, so getters return copies")
	a.Run = func(pass *analysis.Pass) (any, error) { return nil, run(pass, *immutable) }
	return a
}

// checker holds the state of one pass.
type checker struct {
	pass      *analysis.Pass
	fiber     *fiberTypes
	local     map[*ssa.Function]*summary // functions of this package, nil while one is being solved
	calls     map[token.Pos]*ast.CallExpr
	reported  map[token.Pos]bool
	assigned  map[globalField]bool // package-level variables, or their fields, that something may change
	funcs     []*ssa.Function
	immutable bool
}

func run(pass *analysis.Pass, immutable bool) error {
	ssaInfo, ok := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	if !ok {
		return fmt.Errorf("requestlife: no SSA form for %s", pass.Pkg.Path())
	}
	c := &checker{
		pass:      pass,
		fiber:     newFiberTypes(pass.Pkg),
		local:     map[*ssa.Function]*summary{},
		reported:  map[token.Pos]bool{},
		immutable: immutable,
	}
	roots := make([]*ssa.Function, 0, len(ssaInfo.SrcFuncs)+1)
	for _, fn := range ssaInfo.SrcFuncs {
		if fn.Parent() == nil {
			roots = append(roots, fn)
		}
	}
	// Function literals in package-level variables belong to init.
	if init := ssaInfo.Pkg.Func("init"); init != nil {
		roots = append(roots, init)
		ssaInfo.SrcFuncs = append(ssaInfo.SrcFuncs, init)
		ssaInfo.SrcFuncs = append(ssaInfo.SrcFuncs, init.AnonFuncs...)
	}
	c.funcs = ssaInfo.SrcFuncs
	for _, fn := range roots {
		s := c.summary(fn)
		if obj, ok := fn.Object().(*types.Func); ok && s != nil && !s.empty() {
			pass.ExportObjectFact(obj, s)
		}
	}
	return nil
}

// summary returns what fn does with its parameters: solved on first use for
// a function of this package, read from its fact for one of another package,
// and nil when nothing is known.
func (c *checker) summary(fn *ssa.Function) *summary {
	if fn.Origin() != nil {
		fn = fn.Origin()
	}
	if s, ok := c.local[fn]; ok {
		return s // nil while fn is being solved: a recursive call is not followed
	}
	if fn.Pkg != nil && fn.Pkg.Pkg == c.pass.Pkg {
		if fn.Parent() != nil || len(fn.Blocks) == 0 {
			return nil
		}
		c.local[fn] = nil
		s := c.solve(fn)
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
	return s
}

// solve analyzes a declared function and its literals, reports the request
// data that escapes them and returns the function's summary.
func (c *checker) solve(fn *ssa.Function) *summary {
	r := newRegion(c, fn)
	r.solve()
	s := &summary{Arity: len(fn.Params), Signals: c.signals(fn, map[*ssa.Function]bool{})}
	for _, res := range r.rets[fn] {
		s.Returns = append(s.Returns, res.val.params)
		s.Holds = append(s.Holds, res.held.params)
	}
	r.forEachInstr(func(instr ssa.Instruction) { r.check(instr, s) })
	return s
}

// check reports the request data that escapes through instr, and records in
// s the parameters that do.
func (r *region) check(instr ssa.Instruction, s *summary) {
	switch in := instr.(type) {
	case *ssa.Store:
		r.checkStore(in, in.Addr, r.deep(in.Val), "stored in", "", s)
	case *ssa.MapUpdate:
		t := r.deep(in.Key)
		t.join(r.deep(in.Value))
		r.checkStore(in, in.Map, t, "stored in", "", s)
	case *ssa.Send:
		r.checkStore(in, in.Chan, r.deep(in.X), "sent on a channel in", "", s)
	case *ssa.Go:
		r.checkGo(in, s)
		r.checkCall(in, s)
	case ssa.CallInstruction:
		r.checkCall(in, s)
	default:
	}
}

// checkStore reports t when addr points into memory that outlives the
// request: a package-level variable, or a variable declared outside any
// request scope and written from inside one. A store into memory a parameter
// points to is left to the caller, which knows what it passed. via names the
// callee that does the store, if it is not instr itself.
func (r *region) checkStore(instr ssa.Instruction, addr ssa.Value, t taint, verb, via string, s *summary) {
	if t.empty() {
		return
	}
	r.roots(addr, func(root ssa.Value) {
		switch root := root.(type) {
		case *ssa.Global:
			if !r.c.deadFlagged(instr) {
				r.escape(instr.Pos(), t, escape{How: fmt.Sprintf("%s package-level variable %s", verb, root.Name())}, via, s)
			}
		case *ssa.Alloc:
			if r.c.inRequestScope(instr.Parent()) && !r.c.inRequestScope(root.Parent()) {
				r.escape(instr.Pos(), t, escape{How: fmt.Sprintf("%s %s, declared outside the handler", verb, root.Comment)}, via, s)
			}
		case *ssa.Parameter:
			if root.Parent() == r.root {
				for j := range 64 {
					if t.params&(1<<j) != 0 {
						s.addStore(paramIndex(root), j)
					}
				}
			}
		default:
		}
	})
}

// deadFlagged reports whether instr only runs while a package-level boolean
// that nothing in its package sets is true. reflect and internal/abi store
// into a dummy variable behind such a flag to steer the compiler's escape
// analysis, and that store never runs.
func (c *checker) deadFlagged(instr ssa.Instruction) bool {
	b := instr.Block()
	for d := b.Idom(); d != nil; d = d.Idom() {
		cond, ok := d.Instrs[len(d.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}
		load, ok := cond.Cond.(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			continue
		}
		if key, ok := globalKey(load.X); ok && !c.isAssigned(key) && d.Succs[0].Dominates(b) {
			return true
		}
	}
	return false
}

// globalField is a package-level variable, or one field of it.
type globalField struct {
	global *ssa.Global
	field  int // -1 for the whole variable
}

func globalKey(addr ssa.Value) (globalField, bool) {
	switch addr := addr.(type) {
	case *ssa.Global:
		return globalField{global: addr, field: -1}, true
	case *ssa.FieldAddr:
		if g, ok := addr.X.(*ssa.Global); ok {
			return globalField{global: g, field: addr.Field}, true
		}
	}
	return globalField{}, false
}

// isAssigned reports whether the package may change key: it stores to it, or
// uses its address for anything but a read.
func (c *checker) isAssigned(key globalField) bool {
	if key.global.Pkg == nil || key.global.Pkg.Pkg != c.pass.Pkg {
		return true
	}
	if c.assigned == nil {
		c.assigned = map[globalField]bool{}
		for _, fn := range c.funcs {
			for _, b := range fn.Blocks {
				for _, instr := range b.Instrs {
					if load, ok := instr.(*ssa.UnOp); ok && load.Op == token.MUL {
						continue
					}
					if _, ok := instr.(*ssa.FieldAddr); ok {
						continue
					}
					for _, op := range instr.Operands(nil) {
						if k, ok := globalKey(*op); ok {
							c.assigned[k] = true
							c.assigned[globalField{global: k.global, field: -1}] = true
						}
					}
				}
			}
		}
	}
	return c.assigned[key] || c.assigned[globalField{global: key.global, field: -1}] && key.field == -1
}

// checkGo reports request data handed to a goroutine that the launching
// function does not wait for and that does not signal its end: nothing can
// join it, so it outlives the handler.
func (r *region) checkGo(g *ssa.Go, s *summary) {
	// Only what the goroutine is handed counts, plus, for a closure, the
	// variables it captured. A pointer to an object that merely holds request
	// data is not enough: the goroutine may never read that field.
	t := r.of(g.Call.Value)
	for _, arg := range g.Call.Args {
		t.join(r.of(arg))
	}
	if t.empty() || r.joined(g, g.Call.Value) {
		return
	}
	r.escape(g.Pos(), t, escape{How: "used by a goroutine that is never waited for", Goroutine: true}, "", s)
}

// checkCall reports request data passed to a callee that lets it escape: one
// whose summary says so, or SendStreamWriter, whose callback runs after the
// handler has returned.
func (r *region) checkCall(instr ssa.CallInstruction, s *summary) {
	call := instr.Common()
	if call.IsInvoke() && call.Method.Name() == "SendStreamWriter" || isStreamWriter(call.StaticCallee()) {
		if _, ok := r.c.fiber.classify(call); ok && len(call.Args) > 0 {
			cb := call.Args[len(call.Args)-1]
			r.escape(instr.Pos(), r.deep(cb), escape{How: "used by the SendStreamWriter callback, which runs after the handler returns"}, "", s)
		}
		return
	}
	callee := call.StaticCallee()
	if callee == nil || r.member[callee] {
		return
	}
	if _, ok := r.c.fiber.classify(call); ok {
		return
	}
	sum := r.c.summary(callee)
	if sum == nil || sum.Arity != len(call.Args) {
		return
	}
	name := r.c.callName(call)
	for _, st := range sum.Stores {
		r.checkStore(instr, call.Args[st.Into], r.deep(call.Args[st.From]), "stored in", name, s)
	}
	for _, e := range sum.Escapes {
		arg := call.Args[e.Param]
		t := r.deep(arg)
		if e.Goroutine {
			t = r.of(arg) // see checkGo
		}
		if t.empty() || e.Goroutine && r.joined(instr, arg) {
			continue
		}
		r.escape(instr.Pos(), t, e, name, s)
	}
}

func isStreamWriter(fn *ssa.Function) bool {
	return fn != nil && fn.Name() == "SendStreamWriter"
}

// escape reports t at pos when it carries request data, and otherwise
// records the parameters it carries as escaping in s. via names the callee
// the value escapes through, if any.
func (r *region) escape(pos token.Pos, t taint, e escape, via string, s *summary) {
	if t.src != nil {
		how := e.How
		if via != "" {
			how = fmt.Sprintf("passed to %s, where it is %s", via, e.How)
		}
		r.c.report(pos, t.src, how)
		return
	}
	for j := range 64 {
		if t.params&(1<<j) != 0 {
			e.Param = j
			s.addEscape(e)
		}
	}
}

func (c *checker) report(pos token.Pos, src *source, how string) {
	if c.reported[pos] {
		return
	}
	c.reported[pos] = true
	d := analysis.Diagnostic{Pos: pos}
	if src.ctx {
		d.Message = fmt.Sprintf("context %s outlives the request: %s", src.name, how)
	} else {
		d.Message = fmt.Sprintf("%s result outlives the request: %s", src.name, how)
		d.Related = []analysis.RelatedInformation{{
			Pos:     src.pos,
			Message: src.name + " returns memory Fiber reuses after the handler",
		}}
	}
	c.pass.Report(d)
}

// inRequestScope reports whether fn, or a function it is nested in, takes a
// Fiber context: what it declares lives at most as long as one request.
func (c *checker) inRequestScope(fn *ssa.Function) bool {
	for ; fn != nil; fn = fn.Parent() {
		for _, p := range fn.Params {
			if c.fiber.isContext(p.Type()) {
				return true
			}
		}
	}
	return false
}

// callName renders the function a call refers to as written: "c.Get",
// "utils.Remember".
func (c *checker) callName(call *ssa.CallCommon) string {
	name, _ := c.callSite(call)
	return name
}

// callSite returns the name of the function a call refers to, as written, and
// the position where the call starts.
func (c *checker) callSite(call *ssa.CallCommon) (string, token.Pos) {
	if c.calls == nil {
		c.calls = map[token.Pos]*ast.CallExpr{}
		for _, f := range c.pass.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					c.calls[ce.Lparen] = ce
				}
				return true
			})
		}
	}
	if ce, ok := c.calls[call.Pos()]; ok {
		return types.ExprString(ce.Fun), ce.Pos()
	}
	if call.IsInvoke() {
		return call.Method.Name(), call.Pos()
	}
	if fn := call.StaticCallee(); fn != nil {
		return fn.Name(), call.Pos()
	}
	return "the call", call.Pos()
}
