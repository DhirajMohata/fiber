package requestlife

import (
	"go/types"
	"maps"

	"golang.org/x/tools/go/ssa"
)

const fiberPath = "github.com/gofiber/fiber/v3"

// lifetime says how long a Fiber getter's result stays valid.
type lifetime uint8

const (
	// unlessImmutable results point into request memory unless the app sets
	// Config.Immutable, which makes Fiber copy them.
	unlessImmutable lifetime = iota + 1
	// always results are request-owned objects, or memory Immutable does not
	// cover, whatever the config.
	always
)

// requestResults lists the methods of fiber.Req whose results point into
// memory Fiber or fasthttp reuses once the handler returns. It follows the
// implementations rather than the godoc: UserAgent, Referer and Subdomains
// alias the request as much as Get does. Methods missing here return copies,
// constants or app-lifetime values (Method, Scheme, BaseURL, FullURL, Port,
// CookieNames, AllCookies, Route), the caller's own arguments (Accepts), or
// depend on the config (IP aliases a proxy header only with TrustProxy).
var requestResults = map[string]lifetime{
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
	"Query":          unlessImmutable,
	"Referer":        unlessImmutable,
	"Subdomains":     unlessImmutable,
	"UserAgent":      unlessImmutable,

	"BodyStream":    always,
	"FormFile":      always,
	"MultipartForm": always,
	"Request":       always,
	"RequestCtx":    always,
	"URI":           always,
}

// responseResults is requestResults for fiber.Res.
var responseResults = map[string]lifetime{
	"ContentType": unlessImmutable,
	"Get":         unlessImmutable,
	"GetHeaders":  unlessImmutable,
	"OriginalURL": unlessImmutable,

	"Body":       always, // the live response buffer, never copied
	"Redirect":   always,
	"RequestCtx": always,
	"Response":   always,
}

// contextResults is requestResults for fiber.Ctx, whose Body, Get and
// ContentType are the request's.
var contextResults = func() map[string]lifetime {
	m := map[string]lifetime{
		"GetReqHeaders":  unlessImmutable,
		"GetRespHeader":  unlessImmutable,
		"GetRespHeaders": unlessImmutable,
		"RequestID":      unlessImmutable,

		"Bind":     always,
		"Redirect": always,
		"Response": always,
	}
	maps.Copy(m, requestResults)
	return m
}()

// functionResults lists the package-level helpers that read the request. They
// are generic, and only their string instantiation aliases: the []byte one
// copies and the others parse.
var functionResults = map[string]lifetime{
	"DomainParam":  unlessImmutable,
	"GetReqHeader": unlessImmutable,
	"Params":       unlessImmutable,
	"Query":        unlessImmutable,
}

// fiberTypes is what the checker knows about the Fiber package the analyzed
// code was compiled against.
type fiberTypes struct {
	ctx   *types.Interface // fiber.Ctx, nil when the package does not depend on Fiber
	kinds map[types.Type]map[string]lifetime
}

func newFiberTypes(pkg *types.Package) *fiberTypes {
	f := &fiberTypes{kinds: map[types.Type]map[string]lifetime{}}
	fiber := findPackage(pkg, fiberPath, map[*types.Package]bool{})
	if fiber == nil {
		return f
	}
	for name, results := range map[string]map[string]lifetime{
		"Ctx": contextResults, "CustomCtx": contextResults, "DefaultCtx": contextResults,
		"Req": requestResults, "DefaultReq": requestResults,
		"Res": responseResults, "DefaultRes": responseResults,
	} {
		if tn, ok := fiber.Scope().Lookup(name).(*types.TypeName); ok {
			f.kinds[tn.Type()] = results
		}
	}
	if tn, ok := fiber.Scope().Lookup("Ctx").(*types.TypeName); ok {
		if iface, ok := tn.Type().Underlying().(*types.Interface); ok {
			f.ctx = iface
		}
	}
	return f
}

// findPackage returns the package with the given path among pkg and its
// transitive imports.
func findPackage(pkg *types.Package, path string, seen map[*types.Package]bool) *types.Package {
	if pkg.Path() == path {
		return pkg
	}
	seen[pkg] = true
	for _, imp := range pkg.Imports() {
		if seen[imp] {
			continue
		}
		if found := findPackage(imp, path, seen); found != nil {
			return found
		}
	}
	return nil
}

// isContext reports whether values of type t are a request's context: one of
// Fiber's context types, or a custom context implementing fiber.Ctx. Fiber only
// hands those out from its pool, so the type alone proves the value belongs to
// a request.
func (f *fiberTypes) isContext(t types.Type) bool {
	if f.ctx == nil {
		return false
	}
	return f.results(t) != nil || types.Implements(t, f.ctx)
}

// results returns the getter table for a Fiber context type, or nil.
func (f *fiberTypes) results(t types.Type) map[string]lifetime {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		// *DefaultCtx is a context, a *Ctx pointing at an interface is not.
		if _, iface := ptr.Elem().Underlying().(*types.Interface); iface {
			return nil
		}
		t = types.Unalias(ptr.Elem())
	}
	if named, ok := t.(*types.Named); ok {
		return f.kinds[named.Origin()]
	}
	return nil
}

// fiberCall describes a call into the Fiber API as the table sees it.
type fiberCall struct {
	lifetime lifetime // what the results alias, zero for copies
	strings  bool     // only string results alias (the generic helpers)
	identity bool     // App.GetString and App.GetBytes: the result is the argument unless Immutable
}

// classify returns how a call into Fiber's own API treats request data, and
// false for calls the table does not describe, which are left to summaries.
func (f *fiberTypes) classify(call *ssa.CallCommon) (fiberCall, bool) {
	var fn *types.Func
	if call.IsInvoke() {
		fn = call.Method
	} else if callee := call.StaticCallee(); callee != nil {
		if callee.Origin() != nil {
			callee = callee.Origin()
		}
		if obj, ok := callee.Object().(*types.Func); ok {
			fn = obj
		}
	}
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != fiberPath {
		return fiberCall{}, false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return fiberCall{}, false
	}
	if recv := sig.Recv(); recv != nil {
		if table := f.results(recv.Type()); table != nil {
			return fiberCall{lifetime: table[fn.Name()]}, true
		}
		if isNamed(recv.Type(), "App") && (fn.Name() == "GetString" || fn.Name() == "GetBytes") {
			return fiberCall{identity: true}, true
		}
		return fiberCall{}, false
	}
	if lt, ok := functionResults[fn.Name()]; ok {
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
