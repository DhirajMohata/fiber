package requestlife

import (
	"go/token"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// joined reports whether the goroutine that runs fn, started or handed over at
// instr, can end before the handler does: the launching function waits after
// it, the goroutine signals its end, or the context was abandoned to it,
// which is how the timeout middleware and ScheduleReclaim keep a context out
// of the pool until the goroutine is done with it.
func (r *region) joined(instr ssa.Instruction, fn ssa.Value) bool {
	return waitsAfter(instr) || r.c.signalsValue(fn) || abandons(instr.Parent())
}

// abandons reports whether fn calls Abandon on a context.
func abandons(fn *ssa.Function) bool {
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			if call, ok := instr.(ssa.CallInstruction); ok && calls(call.Common(), "Abandon") {
				return true
			}
		}
	}
	return false
}

// waitsAfter reports whether the function running instr may block on another
// goroutine after it: a channel receive, a select or a Wait call, which is
// how a handler joins the goroutines it starts (sync.WaitGroup,
// errgroup.Group, a result channel).
func waitsAfter(instr ssa.Instruction) bool {
	start := instr.Block()
	seen := map[*ssa.BasicBlock]bool{}
	queue := []*ssa.BasicBlock{start}
	for len(queue) > 0 {
		b := queue[0]
		queue = queue[1:]
		instrs := b.Instrs
		if b == start && !seen[b] {
			for i, in := range instrs {
				if in == instr {
					instrs = instrs[i+1:]
					break
				}
			}
		}
		seen[b] = true
		if slices.ContainsFunc(instrs, blocks) {
			return true
		}
		for _, succ := range b.Succs {
			if !seen[succ] {
				queue = append(queue, succ)
			}
		}
	}
	return false
}

func blocks(instr ssa.Instruction) bool {
	switch in := instr.(type) {
	case *ssa.UnOp:
		return in.Op == token.ARROW
	case *ssa.Select:
		return true
	case ssa.CallInstruction:
		return calls(in.Common(), "Wait")
	default:
		return false
	}
}

// calls reports whether call invokes a function or method with the given name.
func calls(call *ssa.CallCommon, name string) bool {
	if call.IsInvoke() {
		return call.Method.Name() == name
	}
	if fn := call.StaticCallee(); fn != nil {
		return fn.Name() == name
	}
	return false
}

// signalsValue reports whether running the function value v ends with a
// signal another goroutine can wait for.
func (c *checker) signalsValue(v ssa.Value) bool {
	switch v := v.(type) {
	case *ssa.Function:
		return c.signals(v, map[*ssa.Function]bool{})
	case *ssa.MakeClosure:
		if fn, ok := v.Fn.(*ssa.Function); ok {
			return c.signals(fn, map[*ssa.Function]bool{})
		}
	}
	return false
}

// signals reports whether fn, or a function it calls directly, sends on a
// channel, closes one, or calls a Done method such as sync.WaitGroup.Done.
func (c *checker) signals(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn.Origin() != nil {
		fn = fn.Origin()
	}
	if seen[fn] {
		return false
	}
	seen[fn] = true
	if len(fn.Blocks) == 0 {
		s := c.summary(fn)
		return s != nil && s.Signals
	}
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			switch in := instr.(type) {
			case *ssa.Send:
				return true
			case ssa.CallInstruction:
				call := in.Common()
				if b, ok := call.Value.(*ssa.Builtin); ok && b.Name() == "close" || calls(call, "Done") {
					return true
				}
				if callee := call.StaticCallee(); callee != nil && c.signals(callee, seen) {
					return true
				}
			}
		}
	}
	return false
}
