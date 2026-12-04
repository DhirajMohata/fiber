package requestlife

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"
)

const fiberPath = "github.com/gofiber/fiber/v3"

// goroutinesCopy lists Fiber packages whose goroutines only read copies: the
// client copies the request before its transport goroutine starts.
var goroutinesCopy = map[string]bool{fiberPath + "/client": true}

// lifetime says how long a Fiber getter's result stays valid.
type lifetime uint8

const (
	// unlessImmutable results alias request memory unless Config.Immutable
	// makes Fiber copy them.
	unlessImmutable lifetime = iota + 1
	// always results are request-owned objects or memory Immutable doesn't
	// cover.
	always
	// parsed results are request-owned objects whose strings are fresh
	// copies.
	parsed
)

// queryMethod is the Query key, shared by every table below.
const queryMethod = "Query"

// requestGetters lists fiber.Req methods whose results point into memory
// Fiber or fasthttp reuses after the handler returns. Built from the code, not
// the godoc: UserAgent, Referer and Subdomains alias just like Get. Anything
// missing returns copies, constants, app-lifetime values, the caller's own
// args (Accepts), or depends on config (IP aliases a proxy header only with
// TrustProxy). sources_test.go lists them.
var requestGetters = map[string]lifetime{
	"AcceptEncoding": unlessImmutable,
	"AcceptLanguage": unlessImmutable,
	"Authorization":  unlessImmutable,
	"Bearer":         unlessImmutable,
	"Body":           unlessImmutable, // copied when decoding a Content-Encoding, aliased otherwise
	"BodyRaw":        unlessImmutable,
	"Charset":        unlessImmutable,
	"ContentType":    unlessImmutable,
	"Cookies":        unlessImmutable,
	"FormValue":      unlessImmutable,
	"Get":            unlessImmutable,
	"GetAll":         unlessImmutable,
	"GetHeaders":     unlessImmutable,
	"Host":           unlessImmutable,
	"Hostname":       unlessImmutable,
	"IPs":            unlessImmutable,
	"IfNoneMatch":    unlessImmutable,
	"MediaType":      unlessImmutable,
	"Origin":         unlessImmutable,
	"OriginalURL":    unlessImmutable,
	"Params":         unlessImmutable,
	"Path":           unlessImmutable,
	"Protocol":       unlessImmutable,
	"Queries":        unlessImmutable,
	queryMethod:      unlessImmutable,
	"Referer":        unlessImmutable,
	"Subdomains":     unlessImmutable,
	"UserAgent":      unlessImmutable,

	"BodyStream":    always,
	"FormFile":      parsed,
	"MultipartForm": parsed,
	"Request":       always,
	"RequestCtx":    always,
	"URI":           always,
}

// responseGetters is requestGetters for fiber.Res.
var responseGetters = map[string]lifetime{
	"ContentType": unlessImmutable,
	"Get":         unlessImmutable,
	"GetHeaders":  unlessImmutable,
	"OriginalURL": unlessImmutable,

	"Body":       always, // live response buffer, never copied
	"Redirect":   always,
	"RequestCtx": always,
	"Response":   always,
}

// contextGetters is requestGetters for fiber.Ctx; its Body, Get and
// ContentType are the request's.
var contextGetters = func() map[string]lifetime {
	m := map[string]lifetime{
		"GetReqHeaders":  unlessImmutable,
		"GetRespHeader":  unlessImmutable,
		"GetRespHeaders": unlessImmutable,
		"RequestID":      unlessImmutable,

		"Bind":     always,
		"Redirect": always,
		"Response": always,
	}
	maps.Copy(m, requestGetters)
	return m
}()

// functionGetters lists package-level helpers that read the request. Only
// string results alias: these are generic, the []byte versions copy and other
// types get parsed into new values.
var functionGetters = map[string]lifetime{
	"DomainParam":  unlessImmutable,
	"GetReqHeader": unlessImmutable,
	"Params":       unlessImmutable,
	queryMethod:    unlessImmutable,
}

// bindMethods lists fiber.Bind methods that write request-aliasing strings
// into their argument. They use utils.UnsafeString regardless of config, so
// Immutable doesn't help, except for URI: route params do get copied. All runs
// the query, header and cookie binders too. Form aliases url-encoded bodies;
// multipart ones become new strings. Body is left out: it decodes JSON, XML
// etc. into new values and only hands form bodies to Form.
var bindMethods = map[string]lifetime{
	"All":        always,
	"Cookie":     always,
	"Form":       always,
	"Header":     always,
	queryMethod:  always,
	"RespHeader": always,
	"URI":        unlessImmutable,
}

// fiberTypes is what the checker knows about the Fiber version the code was
// built against.
type fiberTypes struct {
	ctx     *types.Interface // nil when the package doesn't use Fiber
	getters map[types.Type]map[string]lifetime
}

func newFiberTypes(pkg *types.Package) *fiberTypes {
	f := &fiberTypes{getters: map[types.Type]map[string]lifetime{}}
	fiber := findFiber(pkg)
	if fiber == nil {
		return f
	}
	scope := fiber.Scope()
	for name, results := range map[string]map[string]lifetime{
		"Ctx": contextGetters, "CustomCtx": contextGetters, "DefaultCtx": contextGetters,
		"Req": requestGetters, "DefaultReq": requestGetters,
		"Res": responseGetters, "DefaultRes": responseGetters,
	} {
		if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
			f.getters[tn.Type()] = results
		}
	}
	if tn, ok := scope.Lookup("Ctx").(*types.TypeName); ok {
		if iface, ok := tn.Type().Underlying().(*types.Interface); ok {
			f.ctx = iface
		}
	}
	return f
}

// findFiber returns Fiber's package if it's pkg or a transitive import.
func findFiber(pkg *types.Package) *types.Package {
	for p := range imports(pkg) {
		if p.Path() == fiberPath {
			return p
		}
	}
	return nil
}

// isContext reports whether t is a request context: a Fiber context type or a
// custom one implementing fiber.Ctx. Handlers only get these from Fiber's
// pool, so any param of such a type is a live request context.
func (f *fiberTypes) isContext(t types.Type) bool {
	if f.ctx == nil {
		return false
	}
	return f.getterTable(t) != nil || types.Implements(t, f.ctx)
}

// readsNone reports whether call reads no request data: len or cap, or a
// context's Done, Err or Deadline (Fiber's ignore their receiver).
func (r *region) readsNone(call *ssa.CallCommon) bool {
	if b, ok := call.Value.(*ssa.Builtin); ok {
		return b.Name() == "len" || b.Name() == "cap"
	}
	if !call.IsInvoke() || !isStdContext(call.Value.Type()) && !r.c.fiber.isContext(call.Value.Type()) {
		return false
	}
	name := call.Method.Name()
	return name == doneMethod || name == "Err" || name == "Deadline"
}

// getterTable returns the getter table for a Fiber context type, or nil.
func (f *fiberTypes) getterTable(t types.Type) map[string]lifetime {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		// *DefaultCtx is a context; *Ctx (pointer to an interface) isn't.
		if _, iface := ptr.Elem().Underlying().(*types.Interface); iface {
			return nil
		}
		t = types.Unalias(ptr.Elem())
	}
	if named, ok := t.(*types.Named); ok {
		return f.getters[named.Origin()]
	}
	return nil
}

// fiberCall is how the tables see one call into Fiber's API.
type fiberCall struct {
	lifetime lifetime // what results alias, zero for copies
	binds    lifetime // what strings a binder writes into its arg alias
	strings  bool     // only string results alias (generic helpers)
	identity bool     // App.GetString/GetBytes: returns the arg unless Immutable
}

// classify returns how a Fiber API call treats request data, or false for
// calls the tables don't cover; summaries handle those.
func (f *fiberTypes) classify(call *ssa.CallCommon) (fiberCall, bool) {
	var fn *types.Func
	if call.IsInvoke() {
		fn = call.Method
	} else if callee := call.StaticCallee(); callee != nil && len(callee.FreeVars) == 0 {
		// A method value wrapper binds its receiver instead of taking it,
		// so the table doesn't fit.
		if obj, ok := callee.Object().(*types.Func); ok {
			fn = obj
		}
	}
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != fiberPath {
		return fiberCall{}, false
	}
	if recv := fn.Signature().Recv(); recv != nil {
		if table := f.getterTable(recv.Type()); table != nil {
			return fiberCall{lifetime: table[fn.Name()]}, true
		}
		if isNamed(recv.Type(), "App") && (fn.Name() == "GetString" || fn.Name() == "GetBytes") {
			return fiberCall{identity: true}, true
		}
		if isNamed(recv.Type(), "Bind") {
			return fiberCall{binds: bindMethods[fn.Name()]}, true // the rest decode into new values
		}
		return fiberCall{}, false
	}
	if lt, ok := functionGetters[fn.Name()]; ok {
		return fiberCall{lifetime: lt, strings: true}, true
	}
	return fiberCall{}, false
}

// sourceKind says what a source hands out.
type sourceKind uint8

const (
	contextSource sourceKind = iota // the context itself
	resultSource                    // the result of a getter
	parsedSource                    // a parsed getter's result; its strings are copies
	boundSource                     // what a binder wrote into the caller's value
	handlerSource                   // another package's handler method that keeps data in its receiver
	helperSource                    // result of a func that read it from a context passed in
)

// source is where request data enters a func: a Fiber context or a call that
// read request memory through one.
type source struct {
	name  string // "c" for a context, "c.Get" for a call
	pos   token.Pos
	scope token.Pos // the handler that read it, or NoPos
	kind  sourceKind
}

// newSource returns a source at pos, scoped to the handler around it.
func (c *checker) newSource(name string, pos token.Pos, kind sourceKind) *source {
	scope := token.NoPos
	i, found := slices.BinarySearchFunc(c.handlers, pos, func(h ast.Node, p token.Pos) int { return cmp.Compare(h.Pos(), p) })
	if !found {
		i--
	}
	if i >= 0 && pos < c.handlers[i].End() {
		scope = c.handlers[i].Pos()
	}
	return &source{name: name, pos: pos, scope: scope, kind: kind}
}

// kindIs returns a predicate for sources of kind k.
func kindIs(k sourceKind) func(*source) bool {
	return func(s *source) bool { return s.kind == k }
}

// better reports whether s is a more useful source than old: data read from
// the context beats the context itself, then the earliest wins, so diagnostics
// don't depend on fixpoint order.
func (s *source) better(old *source) bool {
	switch {
	case s == nil:
		return false
	case old == nil:
		return true
	case (s.kind == contextSource) != (old.kind == contextSource):
		return old.kind == contextSource
	default:
		return s.pos < old.pos
	}
}

// fiberResults applies the getter table to a call into Fiber's API.
func (r *region) fiberResults(call *ssa.CallCommon, fc fiberCall) []result {
	sig := call.Signature()
	results := make([]result, sig.Results().Len())
	from := r.receiver(call)
	switch {
	case fc.identity:
		if !r.c.immutable {
			results[0].val = r.of(call.Args[1])
		}
		return results
	case fc.binds != 0:
		if t := r.bound(call, fc); !t.empty() {
			for l := range r.of(call.Args[len(call.Args)-1]).pts {
				r.write(l, info{taint: t})
			}
		}
		return results
	}
	for i := range results {
		typ := sig.Results().At(i).Type()
		switch {
		case r.c.fiber.isContext(typ) || isNamed(typ, "Bind"):
			// Chainers like c.Status(200) return their receiver.
			results[i].val = info{taint: from}
		case r.live(fc.lifetime) && !isError(typ) && (!fc.strings || isString(typ)):
			t := r.derive(call, from, resultSource)
			if fc.lifetime == parsed {
				t.srcs = slices.Clone(t.srcs)
				for i, s := range t.srcs {
					t.srcs[i] = &source{name: s.name, pos: s.pos, scope: s.scope, kind: parsedSource}
				}
			}
			results[i].val = info{taint: t}
		}
	}
	return results
}

// live reports whether memory with lifetime lt gets reused after the handler
// under the analyzed config.
func (r *region) live(lt lifetime) bool {
	return lt == always || lt == parsed || lt == unlessImmutable && !r.c.immutable
}

// bound returns the request data a binder call writes into its last arg.
func (r *region) bound(call *ssa.CallCommon, fc fiberCall) taint {
	from := r.receiver(call)
	if fc.binds == 0 || !r.live(fc.binds) || from.empty() {
		return taint{}
	}
	name, pos := r.c.callSite(call)
	return taint{srcs: []*source{r.c.newSource(name, pos, boundSource)}, params: from.params}
}

// receiver returns the request data of the context a Fiber call works on: its
// receiver, a *Bind, or a context passed to a package-level helper.
func (r *region) receiver(call *ssa.CallCommon) taint {
	var t taint
	if call.IsInvoke() {
		t = r.of(call.Value).taint
	}
	for _, arg := range call.Args {
		if r.c.fiber.isContext(arg.Type()) || isNamed(arg.Type(), "Bind") {
			t.join(r.of(arg).taint)
		}
	}
	return t
}

// derive renames a context flowing into a call's result as data read by that
// call, so the diagnostic points at the call.
func (r *region) derive(call *ssa.CallCommon, t taint, kind sourceKind) taint {
	if slices.ContainsFunc(t.srcs, kindIs(contextSource)) {
		name, pos := r.c.callSite(call)
		t.srcs = slices.Clone(t.srcs)
		for i, s := range t.srcs {
			if s.kind == contextSource {
				t.srcs[i] = r.c.newSource(name, pos, kind)
			}
		}
	}
	return t
}
