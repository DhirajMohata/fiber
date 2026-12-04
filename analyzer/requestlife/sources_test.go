package requestlife

import (
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
)

// notAliasing lists the methods of fiber.Ctx, fiber.Req and fiber.Res whose
// results can hold pointers but never point into request memory, checked
// against their implementations. A new method fails Test_GetterTables until
// it is added here or to the tables in sources.go.
var notAliasing = map[string]string{
	"Accepts":                  "returns one of the caller's offers",
	"AcceptsCharsets":          "returns one of the caller's offers",
	"AcceptsEncodings":         "returns one of the caller's offers",
	"AcceptsLanguages":         "returns one of the caller's offers",
	"AcceptsLanguagesExtended": "returns one of the caller's offers",
	"AllCookies":               "copies names and values",
	"App":                      "app lifetime",
	"BaseURL":                  "a fresh buffer per request",
	"ClientHelloInfo":          "connection lifetime, not recycled",
	"Context":                  "the user context, documented to outlive the handler",
	"CookieNames":              "copies the names",
	"Endpoint":                 "a route of the router",
	"FullPath":                 "the path of a route of the router",
	"FullURL":                  "copied out of a pooled buffer",
	"GetCookie":                "copies every field",
	"GetCookies":               "copies every field",
	"GetRouteURL":              "built in a fresh buffer",
	"IP":                       "a fresh string unless TrustProxy reads it from a proxy header",
	"LocalAddr":                "connection lifetime",
	"Locals":                   "whatever the handlers stored",
	"Method":                   "one of the app's method names, or a copy",
	"MountPath":                "app lifetime",
	"Port":                     "formatted, or a substring of the connection's address",
	"Range":                    "parsed into fresh values",
	"RemoteAddr":               "connection lifetime",
	"Route":                    "a route of the router",
	"RouteName":                "app lifetime",
	"Scheme":                   "a constant",
	"String":                   "copied out of a pooled buffer", //nolint:usestdlibvars // Ctx.String, not constant.String
	"Value":                    "whatever the handlers stored",
}

func Test_GetterTables(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		iface   reflect.Type
		results map[string]lifetime
		name    string
	}{
		{name: "Ctx", iface: reflect.TypeFor[fiber.Ctx](), results: contextGetters},
		{name: "Req", iface: reflect.TypeFor[fiber.Req](), results: requestGetters},
		{name: "Res", iface: reflect.TypeFor[fiber.Res](), results: responseGetters},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for name := range tc.results {
				_, ok := tc.iface.MethodByName(name)
				require.True(t, ok, "%s has no method %s", tc.name, name)
			}
			for m := range tc.iface.Methods() {
				_, listed := tc.results[m.Name]
				_, reviewed := notAliasing[m.Name]
				if m.IsExported() && !listed && !reviewed && slices.ContainsFunc(slices.Collect(m.Type.Outs()), mayPoint) {
					t.Errorf("%s.%s can return request memory: classify it in sources.go, or add it with a reason to notAliasing in sources_test.go", tc.name, m.Name)
				}
			}
		})
	}
}

// Test_FiberNames checks the other Fiber names the analyzer matches against the
// real types, since the test stubs could drift from them.
func Test_FiberNames(t *testing.T) {
	t.Parallel()
	names := map[reflect.Type][]string{
		reflect.TypeFor[fiber.Ctx]():       {"Bind", "Hijack", "SendStreamWriter"},
		reflect.TypeFor[fiber.CustomCtx](): {"Abandon"},
		reflect.TypeFor[*fiber.App]():      {"GetBytes", "GetString"},
		reflect.TypeFor[*fiber.Bind]():     slices.Collect(maps.Keys(bindMethods)),
		reflect.TypeFor[*fiber.State]():    {"Set"},
	}
	for typ, methods := range names {
		for _, name := range methods {
			_, ok := typ.MethodByName(name)
			require.True(t, ok, "%s has no method %s", typ, name)
		}
	}
}

// The helpers in functionGetters, which reflection cannot look up by name.
var _ = []any{fiber.DomainParam, fiber.GetReqHeader[string], fiber.Params[string], fiber.Query[string]}

// mayPoint reports whether a value of type t can hold a pointer. Contexts are
// tracked by their type, and times and done channels never point into a
// request.
func mayPoint(t reflect.Type) bool {
	if t.Implements(reflect.TypeFor[fiber.Ctx]()) || t == reflect.TypeFor[fiber.Req]() || t == reflect.TypeFor[fiber.Res]() ||
		t == reflect.TypeFor[time.Time]() || t == reflect.TypeFor[<-chan struct{}]() {
		return false
	}
	switch t.Kind() {
	case reflect.String, reflect.Slice, reflect.Map, reflect.Pointer, reflect.Interface,
		reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return t != reflect.TypeFor[error]()
	case reflect.Array:
		return mayPoint(t.Elem())
	case reflect.Struct:
		for f := range t.Fields() {
			if mayPoint(f.Type) {
				return true
			}
		}
	default:
	}
	return false
}
