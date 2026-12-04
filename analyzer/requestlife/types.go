package requestlife

import (
	"go/types"
)

func isUnsafePointer(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.UnsafePointer
}

// holdsRefs reports whether a t can point to memory. Numbers, bools and
// structs of them are just copied.
func holdsRefs(t types.Type) bool {
	return typeHas(t, 0, func(t types.Type) bool { return isPointerLike(t) || isString(t) })
}

// carries reports whether a t can hold request data or point to memory that
// does: anything but numbers, bools and pointers to them.
func carries(t types.Type) bool {
	return typeHas(t, deep, func(t types.Type) bool {
		switch u := t.Underlying().(type) {
		case *types.Basic:
			return u.Info()&types.IsString != 0 || u.Kind() == types.UnsafePointer
		case *types.Slice:
			return isByte(u.Elem())
		case *types.Interface, *types.Signature:
			return true
		default:
			return false
		}
	})
}

func isPointerLike(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return true
	default:
		return isUnsafePointer(t)
	}
}

// bindable reports whether the binder can put a string into a t through
// exported fields, pointers, slices and maps. It uses reflection, so unexported
// fields (time.Time's) are never written. Interfaces and type params count.
func bindable(t types.Type) bool {
	return typeHas(t, deep|exported, func(t types.Type) bool {
		switch u := t.Underlying().(type) {
		case *types.Slice:
			return isByte(u.Elem())
		case *types.Interface:
			return true
		default:
			return isString(u)
		}
	})
}

// holdsBytes reports whether a t can view a byte buffer directly (strings,
// byte slices, containers of them), not through a pointer or interface. A type
// param may be a string.
func holdsBytes(t types.Type) bool {
	return typeHas(t, 0, func(t types.Type) bool {
		if _, ok := t.(*types.TypeParam); ok || isString(t) {
			return true
		}
		s, ok := t.Underlying().(*types.Slice)
		return ok && isByte(s.Elem())
	})
}

// look says what else typeHas looks through besides arrays, slices, maps and
// struct fields.
type look uint8

const (
	deep     look = 1 << iota // follow pointers and channels
	exported                  // only fields reflection can set: exported or embedded
)

// typeHas reports whether pred holds for t or anything inside it: elements,
// map keys, struct fields, and with deep, pointer and channel targets.
func typeHas(t types.Type, how look, pred func(types.Type) bool) bool {
	seen := map[types.Type]bool{}
	var has func(t types.Type) bool
	has = func(t types.Type) bool {
		if seen[t] {
			return false
		}
		seen[t] = true
		if pred(t) {
			return true
		}
		switch u := t.Underlying().(type) {
		case *types.Array:
			return has(u.Elem())
		case *types.Slice:
			return has(u.Elem())
		case *types.Map:
			return has(u.Key()) || has(u.Elem())
		case *types.Pointer:
			return how&deep != 0 && has(u.Elem())
		case *types.Chan:
			return how&deep != 0 && has(u.Elem())
		case *types.Struct:
			for i := range u.NumFields() {
				if f := u.Field(i); (how&exported == 0 || f.Exported() || f.Embedded()) && has(f.Type()) {
					return true
				}
			}
		case *types.Tuple:
			for i := range u.Len() {
				if has(u.At(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	return has(t)
}

// elem returns a slice's element type, also for a type param constrained to
// one slice type like S ~[]E.
func elem(t types.Type) types.Type {
	u := t.Underlying()
	if iface, ok := u.(*types.Interface); ok && iface.NumEmbeddeds() == 1 {
		u = iface.EmbeddedType(0)
		if union, ok := u.(*types.Union); ok && union.Len() == 1 {
			u = union.Term(0).Type()
		}
		u = u.Underlying()
	}
	if s, ok := u.(*types.Slice); ok {
		return s.Elem()
	}
	return types.Typ[types.Invalid]
}

const contextPath = "context"

// isStdContext reports whether t is context.Context.
func isStdContext(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == "Context" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == contextPath
}

func isError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

func isByte(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Byte
}

func isString(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}

func structOf(t types.Type) *types.Struct {
	if st, ok := t.Underlying().(*types.Struct); ok {
		return st
	}
	return nil
}

// isNamed reports whether t, or what it points to, is the Fiber type name.
func isNamed(t types.Type, name string) bool {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == fiberPath
}
