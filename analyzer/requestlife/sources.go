package requestlife

import (
	"go/token"
	"go/types"
	"maps"

	"golang.org/x/tools/go/ssa"
)

const fiberPath = "github.com/gofiber/fiber/v3"

// goroutinesCopy lists the Fiber packages whose goroutines read only copies:
// the client copies the request before its transport goroutine starts.
var goroutinesCopy = map[string]bool{fiberPath + "/client": true}

// lifetime says how long a Fiber getter's result stays valid.
type lifetime uint8

const (
	// unlessImmutable results point into request memory unless the app sets
	// Config.Immutable, which makes Fiber copy them.
	unlessImmutable lifetime = iota + 1
	// always results are request-owned objects, or memory Immutable does not
	// cover, whatever the config.
	always
	// parsed results are request-owned objects parsed from the request, whose
	// strings are new copies.
	parsed
)

// queryMethod keys Query in the tables below, which all have one.
const queryMethod = "Query"

// requestGetters lists the methods of fiber.Req whose results point into
// memory Fiber or fasthttp reuses once the handler returns. It follows the
// implementations rather than the godoc: UserAgent, Referer and Subdomains
// alias the request as much as Get does. Methods missing here return copies,
// constants or app-lifetime values (Method, Scheme, BaseURL, FullURL, Port,
// CookieNames, AllCookies, Route), the caller's own arguments (Accepts), or
// depend on the config (IP aliases a proxy header only with TrustProxy).
var requestGetters = map[string]lifetime{
	"AcceptEncoding": unlessImmutable,
	"AcceptLanguage": unlessImmutable,
	"Authorization":  unlessImmutable,
	"Bearer":         unlessImmutable,
	"Body":           unlessImmutable, // copied when a Content-Encoding is undone, aliased otherwise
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

	"Body":       always, // the live response buffer, never copied
	"Redirect":   always,
	"RequestCtx": always,
	"Response":   always,
}

// contextGetters is requestGetters for fiber.Ctx, whose Body, Get and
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

// functionGetters lists the package-level helpers that read the request. Only
// their string results alias: Params, Query and GetReqHeader are generic, their
// []byte instantiations copy, and other types are parsed into new values.
var functionGetters = map[string]lifetime{
	"DomainParam":  unlessImmutable,
	"GetReqHeader": unlessImmutable,
	"Params":       unlessImmutable,
	queryMethod:    unlessImmutable,
}

// bindMethods lists the fiber.Bind methods that write strings aliasing the request
// into the value they are given. They convert with utils.UnsafeString whatever
// the config, so Immutable does not cover them. URI is the exception: it binds
// route parameters, which Immutable does copy. All also runs the query, header
// and cookie binders. Form aliases a url-encoded body, the usual one; a
// multipart body is parsed into new strings. Body is left out: it decodes
// JSON, XML and the like into new values, and only hands form bodies to Form.
var bindMethods = map[string]lifetime{
	"All":        always,
	"Cookie":     always,
	"Form":       always,
	"Header":     always,
	queryMethod:  always,
	"RespHeader": always,
	"URI":        unlessImmutable,
}

// fiberTypes is what the checker knows about the Fiber package the analyzed
// code was compiled against.
type fiberTypes struct {
	ctx     *types.Interface // fiber.Ctx, nil when the package does not depend on Fiber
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

// findFiber returns Fiber's package if it is pkg or one of its transitive
// imports.
func findFiber(pkg *types.Package) *types.Package {
	for p := range imports(pkg) {
		if p.Path() == fiberPath {
			return p
		}
	}
	return nil
}

// isContext reports whether values of type t are a request's context: one of
// Fiber's context types, or a custom context implementing fiber.Ctx. A handler
// only receives those from Fiber's pool, so a parameter of such a type is a
// request's context.
func (f *fiberTypes) isContext(t types.Type) bool {
	if f.ctx == nil {
		return false
	}
	return f.getterTable(t) != nil || types.Implements(t, f.ctx)
}

// getterTable returns the getter table for a Fiber context type, or nil.
func (f *fiberTypes) getterTable(t types.Type) map[string]lifetime {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		// *DefaultCtx is a context, a *Ctx pointing at an interface is not.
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

// fiberCall describes a call into the Fiber API as the table sees it.
type fiberCall struct {
	lifetime lifetime // what the results alias, zero for copies
	binds    lifetime // what the strings a binder writes into its argument alias
	strings  bool     // only string results alias (the generic helpers)
	identity bool     // App.GetString and App.GetBytes: the result is the argument unless Immutable
}

// classify returns how a call into Fiber's own API treats request data, and
// false for calls the table does not describe, which are left to summaries.
func (f *fiberTypes) classify(call *ssa.CallCommon) (fiberCall, bool) {
	var fn *types.Func
	if call.IsInvoke() {
		fn = call.Method
	} else if callee := call.StaticCallee(); callee != nil && len(callee.FreeVars) == 0 {
		// A method value's wrapper has its receiver bound rather than passed,
		// so the table does not apply to it.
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
			return fiberCall{binds: bindMethods[fn.Name()]}, true // the others decode into new values
		}
		return fiberCall{}, false
	}
	if lt, ok := functionGetters[fn.Name()]; ok {
		return fiberCall{lifetime: lt, strings: true}, true
	}
	return fiberCall{}, false
}

// isNamed reports whether t, or what it points to, is the Fiber type name.
func isNamed(t types.Type, name string) bool {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == fiberPath
}

// sourceKind says what a source hands out.
type sourceKind uint8

const (
	contextSource sourceKind = iota // the context itself
	resultSource                    // the result of a getter
	parsedSource                    // the result of a parsed getter, whose strings are copies
	boundSource                     // what a binder wrote into the caller's value
	handlerSource                   // a handler method of another package that keeps data in its receiver
	helperSource                    // the result of a function that read it from a context it was given
)

// source is where request data enters a function: a Fiber context, or a call
// that read request memory through one.
type source struct {
	name string // "c" for a context, "c.Get" for a call
	pos  token.Pos
	kind sourceKind
}

// better reports whether s names request data more usefully than old: data
// read from the context over the context itself, and otherwise the earliest
// source, so diagnostics do not depend on the order the fixpoint finds them.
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
			// c.Status(200), c.Bind().WithoutAutoHandling() and the like return
			// their receiver.
			results[i].val = info{taint: from}
		case r.live(fc.lifetime) && !isError(typ) && (!fc.strings || isString(typ)):
			t := r.derive(call, from, resultSource)
			if fc.lifetime == parsed && t.src != nil {
				t.src = &source{name: t.src.name, pos: t.src.pos, kind: parsedSource}
			}
			results[i].val = info{taint: t}
		}
	}
	return results
}

// live reports whether memory of the given lifetime is reused after the
// handler under the analyzed configuration.
func (r *region) live(lt lifetime) bool {
	return lt == always || lt == parsed || lt == unlessImmutable && !r.c.immutable
}

// bound returns the request data a binder call writes into its last argument.
func (r *region) bound(call *ssa.CallCommon, fc fiberCall) taint {
	from := r.receiver(call)
	if fc.binds == 0 || !r.live(fc.binds) || from.empty() {
		return taint{}
	}
	name, pos := r.c.callSite(call)
	return taint{src: &source{name: name, pos: pos, kind: boundSource}, params: from.params}
}

// receiver returns the request data held by the context a Fiber call works on:
// its receiver, a *Bind, or a context passed to a package-level helper.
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

// derive turns a context flowing into a call's result into data read by that
// call, a getter or another function, so the diagnostic names the call that
// produced it.
func (r *region) derive(call *ssa.CallCommon, t taint, kind sourceKind) taint {
	if t.src != nil && t.src.kind == contextSource {
		name, pos := r.c.callSite(call)
		t.src = &source{name: name, pos: pos, kind: kind}
	}
	return t
}
