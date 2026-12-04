package requestlife

import (
	"reflect"
	"slices"
	"testing"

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
	"Deadline":                 "a zero time",
	"Done":                     "a nil channel",
	"Endpoint":                 "a route of the router",
	"FullPath":                 "the path of a route of the router",
	"FullURL":                  "copied out of a pooled buffer",
	"GetCookie":                "copies every field",
	"GetCookies":               "copies every field",
	"GetRouteURL":              "built in a fresh buffer",
	"IP":                       "a fresh string unless TrustProxy reads it from a proxy header",
	"IfModifiedSince":          "a parsed time",
	"LocalAddr":                "connection lifetime",
	"Locals":                   "whatever the handlers stored",
	"Method":                   "one of the app's method names, or a copy",
	"MountPath":                "app lifetime",
	"Port":                     "formatted, or a substring of the connection's address",
	"Range":                    "parsed into fresh values",
	"RemoteAddr":               "connection lifetime",
	"Req":                      "a context: tracked by its type",
	"Res":                      "a context: tracked by its type",
	"Route":                    "a route of the router",
	"RouteName":                "app lifetime",
	"Scheme":                   "a constant",
	"StartTime":                "a time value",
	"Status":                   "a context: tracked by its type",
	"String":                   "copied out of a pooled buffer", //nolint:usestdlibvars // Ctx.String, not constant.String
	"Type":                     "a context: tracked by its type",
	"Value":                    "whatever the handlers stored",
}

func Test_GetterTables(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		iface   reflect.Type
		results map[string]lifetime
		name    string
	}{
		{name: "Ctx", iface: reflect.TypeFor[fiber.Ctx](), results: contextResults},
		{name: "Req", iface: reflect.TypeFor[fiber.Req](), results: requestResults},
		{name: "Res", iface: reflect.TypeFor[fiber.Res](), results: responseResults},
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
					t.Errorf("%s.%s returns pointers: add it to the tables in sources.go or to notAliasing", tc.name, m.Name)
				}
			}
		})
	}
	for _, name := range []string{"DomainParam", "GetReqHeader", "Params", "Query"} {
		require.Contains(t, functionResults, name)
	}
}

// mayPoint reports whether a value of type t can hold a pointer.
func mayPoint(t reflect.Type) bool {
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
