package requestlife

import (
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// joined reports whether a goroutine started at instr with these inputs is
// waited for: every path from instr to a return passes a join point that waits
// on something the goroutine can reach (see waitedOn). Join points:
//
//   - a barrier, which joins every goroutine: Wait, a callee that waits on its
//     argument, Abandon on a Fiber context, or stopping a timer;
//   - a receive, or a select case that receives, which joins one goroutine,
//     so it only counts inside every loop instr is in;
//   - the exit of a waiting loop instr is not in, reached only through the
//     loop's own test (see drainExits);
//   - a deferred barrier or an Abandon before instr, which holds at every return.
//
// The branch where the starting call returned an error is assumed to leave
// nothing running, as exec.Cmd.Start cleans up after itself.
func (r *region) joined(instr ssa.Instruction, inputs []ssa.Value) bool {
	if v, ok := instr.(ssa.Value); ok {
		inputs = append(slices.Clip(inputs), v) // e.g. a channel the helper returns
	}
	shared := r.objects(inputs...)
	waits := func(in ssa.Instruction) bool { return overlap(r.joinOn(in), shared) }
	start := instr.Block()
	at := slices.Index(start.Instrs, instr)
	for _, b := range instr.Parent().Blocks {
		for i, in := range b.Instrs {
			ranBefore := b == start && i < at || b != start && b.Dominates(start)
			if ranBefore && lasting(in) && waits(in) {
				return true
			}
		}
	}
	// Look for a path to a return that never waits.
	loops := loopsOf(instr.Parent())
	perGoroutine := func(b *ssa.BasicBlock) bool { // b runs once per goroutine started at instr
		for _, body := range loops {
			if body[start] && !body[b] {
				return false
			}
		}
		return true
	}
	// One receive joins one goroutine: a path needs one for instr plus one per
	// later go statement on the same channel.
	later := laterGos(instr)
	need := func(recv ssa.Instruction) int {
		n := 1
		for _, g := range later {
			if overlap(r.objects(append([]ssa.Value{g.Call.Value}, g.Call.Args...)...), r.joinOn(recv)) {
				n++
			}
		}
		return n
	}
	exits := drainExits(loops, start, func(in ssa.Instruction) bool { return waits(in) || r.collects(in, shared) })
	type step struct {
		b   *ssa.BasicBlock
		got int // receives so far
	}
	seen := map[step]bool{}
	queue := []step{{start, 0}}
	for rest := start.Instrs[at+1:]; len(queue) > 0; rest = nil {
		cur := queue[0]
		queue = queue[1:]
		if rest == nil {
			rest = cur.b.Instrs
		}
		done := exits[cur.b]
		for _, in := range rest {
			if done || !waits(in) {
				continue
			}
			switch recv, ok := in.(*ssa.UnOp); {
			case !ok || recv.Op != token.ARROW:
				done = true
			case perGoroutine(in.Block()):
				cur.got++
				done = cur.got >= need(in)
			}
		}
		if done {
			continue
		}
		if _, ok := cur.b.Instrs[len(cur.b.Instrs)-1].(*ssa.Return); ok {
			return false
		}
		for _, s := range cur.b.Succs {
			next := step{s, min(cur.got, len(later))}
			if !seen[next] && (s != r.settled(cur.b, instr, shared) || !perGoroutine(cur.b)) {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return true
}

// laterGos returns the go statements other than instr that can run after it.
func laterGos(instr ssa.Instruction) []*ssa.Go {
	var gos []*ssa.Go
	start := instr.Block()
	seen := map[*ssa.BasicBlock]bool{}
	queue := []*ssa.BasicBlock{start}
	for rest := start.Instrs[slices.Index(start.Instrs, instr)+1:]; len(queue) > 0; rest = nil {
		b := queue[0]
		queue = queue[1:]
		if rest == nil {
			rest = b.Instrs
		}
		for _, in := range rest {
			if g, ok := in.(*ssa.Go); ok && in != instr && !slices.Contains(gos, g) {
				gos = append(gos, g)
			}
		}
		for _, s := range b.Succs {
			if !seen[s] {
				seen[s] = true
				queue = append(queue, s)
			}
		}
	}
	return gos
}

// lasting reports whether instr, once run, joins at every return: defers run
// there, and an abandoned context is never reused.
func lasting(instr ssa.Instruction) bool {
	if _, ok := instr.(*ssa.Defer); ok {
		return true
	}
	call, ok := instr.(ssa.CallInstruction)
	return ok && calleeName(call.Common()) == "Abandon"
}

// doneMethod is the context method returning its done channel.
const doneMethod = "Done"

// blocks is a set of basic blocks.
type blocks = map[*ssa.BasicBlock]bool

// loopsOf maps each loop header in fn to its body: the blocks that reach a
// jump back to the header without passing through it.
func loopsOf(fn *ssa.Function) map[*ssa.BasicBlock]blocks {
	loops := map[*ssa.BasicBlock]blocks{}
	for _, h := range fn.Blocks {
		stack := slices.DeleteFunc(slices.Clone(h.Preds), func(p *ssa.BasicBlock) bool { return !h.Dominates(p) })
		if len(stack) == 0 {
			continue
		}
		body := blocks{h: true}
		for len(stack) > 0 {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if !body[b] {
				body[b] = true
				stack = append(stack, b.Preds...)
			}
		}
		loops[h] = body
	}
	return loops
}

// drainExits returns the blocks that waiting loops (ones start is not in) exit
// to through their own progress test. Reaching one joins the goroutines started
// before the loop however it's lowered: the loop either ran to the end (one
// receive per goroutine) or not at all, and every loop form skips to the same
// block then. A return, or a break or goto on another condition, leaves early,
// so an exit another block of the loop also jumps to doesn't join.
func drainExits(loops map[*ssa.BasicBlock]blocks, start *ssa.BasicBlock, waits func(ssa.Instruction) bool) blocks {
	exits := blocks{}
	for h, body := range loops {
		waitsIn := func(b *ssa.BasicBlock) bool { return slices.ContainsFunc(b.Instrs, waits) }
		if body[start] || !slices.ContainsFunc(slices.Collect(maps.Keys(body)), waitsIn) {
			continue
		}
		tests := func(b *ssa.BasicBlock) bool {
			if len(b.Instrs) == 1 && len(b.Preds) == 1 { // a bare jump, like a break, taken from its test
				b = b.Preds[0]
			}
			test, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
			return ok && counted(test.Cond, body)
		}
		early := func(b *ssa.BasicBlock) bool { return h.Dominates(b) && !tests(b) }
		for b := range body {
			if tests(b) {
				for _, s := range b.Succs {
					exits[s] = exits[s] || !body[s] && !slices.ContainsFunc(s.Preds, early)
				}
			}
		}
	}
	return exits
}

// collects reports whether instr is a blocking select that only receives from
// channels its function made, one of them in shared, like a loop collecting
// goroutine results. A default, a send, or an outside channel (a timer,
// ctx.Done()) lets it go on without a result.
func (r *region) collects(instr ssa.Instruction, shared map[ssa.Value]bool) bool {
	sel, ok := instr.(*ssa.Select)
	if !ok || !sel.Blocking {
		return false
	}
	hit := false
	for _, st := range sel.States {
		objs := r.objects(st.Chan)
		made := func(obj ssa.Value) bool { mc, ok := obj.(*ssa.MakeChan); return ok && mc.Parent() == sel.Parent() }
		if st.Dir != types.RecvOnly || !slices.ContainsFunc(slices.Collect(maps.Keys(objs)), made) {
			return false
		}
		hit = hit || overlap(objs, shared)
	}
	return hit
}

// counted reports whether test tracks the loop's progress: it depends on a
// loop phi, a range iterator or a drained channel being closed, and on nothing
// the loop received.
func counted(test ssa.Value, body blocks) bool {
	progress := false
	seen := map[ssa.Value]bool{}
	var walk func(v ssa.Value) bool // false when v depends on a received value
	walk = func(v ssa.Value) bool {
		instr, ok := v.(ssa.Instruction)
		if !ok || seen[v] || !body[instr.Block()] {
			return true
		}
		seen[v] = true
		switch v := v.(type) {
		case *ssa.Phi, *ssa.Next:
			progress = true
			return true
		case *ssa.Select:
			return false
		case *ssa.UnOp:
			if v.Op == token.ARROW {
				return false
			}
		case *ssa.Extract:
			if recv, isRecv := v.Tuple.(*ssa.UnOp); isRecv && recv.Op == token.ARROW {
				progress = progress || v.Index == 1 // the channel is closed
				return v.Index == 1
			}
		}
		for _, op := range instr.Operands(nil) {
			if *op != nil && !walk(*op) {
				return false
			}
		}
		return true
	}
	return walk(test) && progress
}

// settled returns the successor of b that needs no wait for instr's goroutine:
// the branch of a select case receiving from shared, or the branch where instr
// returned a non-nil error (a failed start leaves nothing running).
func (r *region) settled(b *ssa.BasicBlock, instr ssa.Instruction, shared map[ssa.Value]bool) *ssa.BasicBlock {
	cond, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return nil
	}
	cmp, ok := cond.Cond.(*ssa.BinOp)
	if !ok || cmp.Op != token.NEQ && cmp.Op != token.EQL {
		return nil
	}
	y, ok := cmp.Y.(*ssa.Const)
	if !ok {
		return nil
	}
	var x any = cmp.X
	ext, isExt := cmp.X.(*ssa.Extract)
	if isExt {
		x = ext.Tuple
	}
	switch sel, isSel := x.(*ssa.Select); {
	case isSel && ext.Index == 0 && cmp.Op == token.EQL:
		k := int(y.Int64())
		if k < 0 || k >= len(sel.States) || sel.States[k].Dir != types.RecvOnly {
			return nil
		}
		// The case waits on the goroutine, or never fires (Fiber's Done
		// returns nil).
		if ch := sel.States[k].Chan; overlap(r.objects(ch), shared) || r.neverReady(ch) {
			return b.Succs[0]
		}
	case x == any(instr) && isError(cmp.X.Type()) && y.IsNil() && cmp.Op == token.NEQ:
		return b.Succs[0]
	case x == any(instr) && isError(cmp.X.Type()) && y.IsNil():
		return b.Succs[1]
	}
	return nil
}

// barriers wait for every goroutine that can reach their receiver. Other Wait
// methods, errgroup's included, wait through these, as their summaries show.
var barriers = map[[2]string]bool{
	{"sync", "WaitGroup.Wait"}: true,
	{"time", "Timer.Stop"}:     true, // AfterFunc's callback never starts
}

// waitedOn returns what instr blocks on until another goroutine acts: a
// receive's channel, a barrier's receiver, the args a callee waits on, or an
// abandoned Fiber context.
func (r *region) waitedOn(instr ssa.Instruction) []ssa.Value {
	switch in := instr.(type) {
	case *ssa.UnOp:
		if in.Op == token.ARROW {
			return append([]ssa.Value{in.X}, r.cancelOf(in.X)...)
		}
	case *ssa.Go:
	case ssa.CallInstruction:
		call := in.Common()
		recv := call.Value
		if !call.IsInvoke() && len(call.Args) > 0 {
			recv = call.Args[0]
		}
		if callee := call.StaticCallee(); callee != nil && barriers[funcID(callee)] ||
			calleeName(call) == "Abandon" && r.c.fiber.isContext(recv.Type()) {
			return []ssa.Value{recv}
		}
		if fn := r.literal(call.Value); fn != nil {
			var on []ssa.Value // a deferred func() { wg.Wait() }(), one level deep
			for in := range instrs(fn) {
				if c, ok := in.(ssa.CallInstruction); !ok || r.literal(c.Common().Value) == nil {
					on = append(on, r.waitedOn(in)...)
				}
			}
			return on
		}
		if s := r.calleeSummary(call); s != nil && s.Waits != 0 {
			var on []ssa.Value
			for j := range s.Waits.all() {
				on = append(on, call.Args[j])
			}
			return on
		}
	}
	return nil
}

// joinOn caches the objects instr waits on (see waitedOn), or nil. Caching is
// safe because memory is fixed once the region is solved.
func (r *region) joinOn(instr ssa.Instruction) map[ssa.Value]bool {
	objs, ok := r.joins[instr]
	if !ok {
		if on := r.waitedOn(instr); on != nil {
			objs = r.objects(on...)
		}
		r.joins[instr] = objs
	}
	return objs
}

// neverDone reports whether context v never finishes on its own: a Fiber
// context, context.Background() or TODO().
func (r *region) neverDone(v ssa.Value) bool {
	switch conv := v.(type) {
	case *ssa.MakeInterface:
		v = conv.X
	case *ssa.ChangeInterface:
		v = conv.X
	}
	if r.c.fiber.isContext(v.Type()) {
		return true
	}
	call, ok := v.(*ssa.Call)
	if !ok || call.Call.StaticCallee() == nil {
		return false
	}
	id := funcID(call.Call.StaticCallee())
	return id == [2]string{contextPath, "Background"} || id == [2]string{contextPath, "TODO"}
}

// neverReady reports whether ch is a never-done context's Done channel, which
// is nil.
func (r *region) neverReady(ch ssa.Value) bool {
	done, ok := ch.(*ssa.Call)
	if !ok || calleeName(&done.Call) != doneMethod {
		return false
	}
	if done.Call.IsInvoke() {
		return r.neverDone(done.Call.Value)
	}
	return len(done.Call.Args) == 1 && r.neverDone(done.Call.Args[0])
}

// cancelOf returns the cancel func, and the vars holding it, when x is
// ctx.Done() for a WithCancel or WithCancelCause ctx on a never-done parent:
// receiving from x waits for whoever calls cancel. A parent with a deadline
// could end it first. ctx itself isn't waited on, since a goroutine using it
// can still be running after cancel.
func (r *region) cancelOf(x ssa.Value) []ssa.Value {
	done, ok := x.(*ssa.Call)
	if !ok || !done.Call.IsInvoke() || done.Call.Method.Name() != doneMethod {
		return nil
	}
	ctx, ok := done.Call.Value.(*ssa.Extract)
	if !ok || ctx.Index != 0 {
		return nil
	}
	call, ok := ctx.Tuple.(*ssa.Call)
	if !ok || call.Call.StaticCallee() == nil {
		return nil
	}
	if id := funcID(call.Call.StaticCallee()); id[0] != contextPath || id[1] != "WithCancel" && id[1] != "WithCancelCause" {
		return nil
	}
	if !r.neverDone(call.Call.Args[0]) {
		return nil
	}
	var cancel []ssa.Value
	for _, ref := range *call.Referrers() {
		if e, ok := ref.(*ssa.Extract); ok && e.Index == 1 {
			cancel = append(cancel, e)
			for _, use := range *e.Referrers() {
				if st, ok := use.(*ssa.Store); ok {
					cancel = append(cancel, st.Addr) // the variable a literal captures
				}
			}
		}
	}
	return cancel
}

// objects returns the values and everything they point to. Each value is its
// own object too, since a call result like errgroup.WithContext's group points
// to no memory the region knows.
func (r *region) objects(vals ...ssa.Value) map[ssa.Value]bool {
	objs := map[ssa.Value]bool{}
	pts := map[loc]bool{}
	for _, v := range vals {
		objs[v] = true
		maps.Copy(pts, r.of(v).pts)
	}
	for l := range r.reachable(pts) {
		objs[l.obj] = true
	}
	return objs
}

// waits returns the root's params it waits on directly, not in a goroutine,
// like a Close that waits for its workers.
func (r *region) waits() params {
	var set params
	for instr := range instrs(r.root) {
		if objs := r.joinOn(instr); objs != nil {
			for i, p := range r.root.Params {
				if overlap(r.objects(p), objs) {
					set = set.with(i)
				}
			}
		}
	}
	return set
}

// overlap reports whether two sets of objects share one.
func overlap(a, b map[ssa.Value]bool) bool {
	for obj := range a {
		if b[obj] {
			return true
		}
	}
	return false
}

// readByCall returns the request data a goroutine started with call reads:
// the literal's reads if it's in the region, else what the callee reaches from
// the args it reads and from the func value.
func (r *region) readByCall(call *ssa.CallCommon) taint {
	if fn := r.literal(call.Value); fn != nil {
		return r.readByLiteral(fn)
	}
	t := r.readByArgs(call)
	if call.StaticCallee() == nil {
		t.join(r.reachValue(call.Value))
	}
	return t
}

// readByArgs returns the request data a callee reaches from the args it reads.
// Without a summary, assume it reads them all.
func (r *region) readByArgs(call *ssa.CallCommon) taint {
	var t taint
	s := r.calleeSummary(call)
	for i, arg := range call.Args {
		if s == nil || !s.Unread.has(i) {
			t.join(r.reachValue(arg))
		}
	}
	return t
}

// unread returns root's params that can carry request data but are never
// read: only addressed, stored into, or read for numbers, like a method that
// locks a mutex field.
func (r *region) unread() params {
	var read params
	r.forEachInstr(func(instr ssa.Instruction) {
		ops := instr.Operands(nil)
		switch in := instr.(type) {
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Phi, *ssa.Field, *ssa.Slice, *ssa.ChangeType,
			*ssa.ChangeInterface, *ssa.MakeInterface, *ssa.TypeAssert, *ssa.SliceToArrayPointer, *ssa.Extract:
			return // just passes its operand on
		case *ssa.Index:
			if isByte(in.Type()) {
				read |= r.of(in.X).params // a byte of a string is data
			}
			return
		case *ssa.UnOp:
			switch {
			case in.Op == token.MUL && isByte(in.Type()):
				read |= r.of(in.X).params // so is a byte of a []byte
				return
			case in.Op == token.MUL && !carries(in.Type()):
				return // a number, like a mutex's state
			}
		case *ssa.Store:
			ops = []*ssa.Value{&in.Val}
		case *ssa.MapUpdate:
			ops = []*ssa.Value{&in.Key, &in.Value}
		case *ssa.Send:
			ops = []*ssa.Value{&in.X}
		case ssa.CallInstruction:
			if r.readsNone(in.Common()) {
				return
			}
			if s := r.calleeSummary(in.Common()); s != nil {
				for i, arg := range in.Common().Args {
					if !s.Unread.has(i) {
						read |= r.of(arg).params
					}
				}
				return
			}
		}
		for _, op := range ops {
			if *op != nil && carries((*op).Type()) {
				read |= r.of(*op).params
			}
		}
	})
	var unread params
	for i, p := range r.root.Params {
		if !read.has(i) && carries(p.Type()) {
			unread = unread.with(i)
		}
	}
	return unread
}

// readByFunc returns the request data a func value run later reads.
func (r *region) readByFunc(v ssa.Value) taint {
	if fn := r.literal(v); fn != nil {
		return r.readByLiteral(fn)
	}
	return r.reachValue(v)
}

// readByLiteral returns the request data fn and its literals read. Params only
// count for fn itself, nested handlers are skipped since they run on their own,
// and if the context itself is read the result names it.
func (r *region) readByLiteral(fn *ssa.Function) taint {
	var t taint
	var ctx *source
	var visit func(f *ssa.Function)
	visit = func(f *ssa.Function) {
		if f != fn && r.c.takesContext(f) {
			return
		}
		for instr := range instrs(f) {
			ops := instr.Operands(nil)
			if call, ok := instr.(ssa.CallInstruction); ok && r.readsNone(call.Common()) {
				continue
			}
			if call, ok := instr.(ssa.CallInstruction); ok && !r.member[call.Common().StaticCallee()] {
				t.join(r.readByArgs(call.Common()))
				ops = []*ssa.Value{&call.Common().Value}
			}
			for _, op := range ops {
				if *op == nil {
					continue
				}
				if p, ok := (*op).(*ssa.Parameter); ok && p.Parent() != fn {
					continue
				}
				if in, ok := r.vals[*op]; ok {
					t.join(in.taint)
					for _, s := range in.srcs {
						if s.kind == contextSource && s.better(ctx) {
							ctx = s
						}
					}
				}
			}
		}
		for _, anon := range f.AnonFuncs {
			visit(anon)
		}
	}
	visit(fn)
	if ctx != nil {
		t.srcs = append(slices.DeleteFunc(slices.Clone(t.srcs), func(s *source) bool { return s.scope == ctx.scope }), ctx)
	}
	return t
}
