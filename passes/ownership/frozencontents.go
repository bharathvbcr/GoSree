package ownership

import (
	"errors"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// What ends the exemption of a frozen value (sharedFrozen) although the alias graph sees nothing: an error, a sync.Map or
// an atomic pointer in it that is seen to come from, or to go to, somewhere else, and a method of an error that is seen to
// write it. The graph takes all of these for values that lead to no memory. What is not seen here ends nothing.

// flow says where the errors and containers in some memory of a function come from and go to. A bit of from or to stands
// for a parameter, or, after those, a captured variable. There is none for the 65th and later ones.
type flow struct {
	from, to uint64
	out      bool // one comes from a package variable, is put in one, or is given to a goroutine that writes it
	writes   bool // the function writes the argument that is asked about, and takes no lock
}

func (f flow) shared() bool { return f.out || f.from|f.to != 0 }

// flowKey asks about operand i of fn, or about result -1-i if i is negative.
type flowKey struct {
	fn *ssa.Function
	i  int
}

// contents finds the flow of one piece of memory of g.
type contents struct {
	flow
	st    *state
	g     *graph
	fr    *frozenRegion      // nil if the memory is not a frozen local
	start map[*node]bool     // the memory that is asked about, if it is frozen: the graph has where all of it goes
	nodes map[*node]bool     // the memory with what was found to be in it, as far as the graph has it
	held  map[ssa.Value]bool // and the rest: pointers to it
	seen  map[ssa.Value]bool // the argument of take
	put   []ssa.Value        // what was put in the memory and is made by g
	walk  map[ssa.Value]bool // the argument of leaves
}

func (st *state) newContents(g *graph) *contents {
	return &contents{st: st, g: g, nodes: map[*node]bool{}, held: map[ssa.Value]bool{}, seen: map[ssa.Value]bool{}, walk: map[ssa.Value]bool{}}
}

// flowOf returns the flow of k, whose function has a body. A call of a function that is being asked about adds nothing.
func (st *state) flowOf(k flowKey) flow {
	if f, ok := st.flows[k]; ok {
		return f
	}
	if st.flows == nil {
		st.flows = map[flowKey]flow{}
	}
	st.flows[k] = flow{}
	c := st.newContents(st.graphOf(k.fn))
	switch n := len(k.fn.Params); {
	case k.i < 0:
		for _, b := range k.fn.Blocks {
			if ret, ok := lastInstr(b).(*ssa.Return); ok {
				c.take(ret.Results[-1-k.i])
			}
		}
	case k.i < n:
		c.hold(k.fn.Params[k.i])
		c.leaves(k.fn.Params[k.i], true)
	default:
		c.hold(k.fn.FreeVars[k.i-n])
		c.leaves(k.fn.FreeVars[k.i-n], false)
	}
	writes := c.writes && !waitsOrLocks(k.fn)
	c.run()
	if c.writes = writes; k.i >= 0 {
		c.from &^= 1 << k.i
		c.to &^= 1 << k.i
	}
	st.flows[k] = c.flow
	return c.flow
}

// waitsOrLocks reports whether fn calls a function of sync or sync/atomic, or a method Lock or Wait, or receives something.
func waitsOrLocks(fn *ssa.Function) (found bool) {
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.UnOp:
			found = found || x.Op == token.ARROW
		case *ssa.Select:
			found = true
		case ssa.CallInstruction:
			if obj := calledObj(x.Common()); obj != nil {
				found = found || obj.Name() == "Lock" || obj.Name() == "Wait" || obj.Pkg() != nil && (obj.Pkg().Path() == "sync" || obj.Pkg().Path() == atomicPkg)
			}
		}
	})
	return found
}

func calledObj(cc *ssa.CallCommon) *types.Func {
	if cc.IsInvoke() {
		return cc.Method
	}
	return ssaFuncObj(cc.StaticCallee())
}

// sharesContents reports whether somebody else is seen to have an error or a container of reg, memory of g that is frozen
// at fr, or returned if that is nil.
func (st *state) sharesContents(g *graph, reg map[*node]bool, fr *frozenRegion) bool {
	c := st.newContents(g)
	c.fr, c.start = fr, reg
	maps.Copy(c.nodes, reg)
	c.run()
	return c.shared()
}

// run finds what is put in the memory, and then where else that goes.
func (c *contents) run() {
	each := func(f func(ssa.Instruction)) {
		for _, fn := range c.g.funcs() {
			ssautil.ForEachInstr(fn, f)
		}
	}
	for n := -1; n != len(c.seen) && !c.out; { // more of the memory may be found on the way
		n = len(c.seen)
		each(c.puts)
	}
	for _, v := range c.put {
		c.leaves(v, true)
	}
	each(func(ins ssa.Instruction) {
		switch v := ins.(type) {
		case *ssa.UnOp:
			if v.Op == token.MUL && c.st.cls.Shareable(v.Type()) && c.holds(v.X) {
				c.leaves(v, true)
			}
		case *ssa.Lookup:
			if c.st.cls.Shareable(v.Type()) && c.holds(v.X) {
				c.leaves(v, true)
			}
		}
	})
}

// isOpaque reports whether t is a type of which the graph has nothing, and whose memory this file follows. A context or a
// logger that others have too is no reason to end anything, and neither is a channel or a pool: who takes something out
// of one has it alone.
func (st *state) isOpaque(t types.Type) bool {
	if _, ok := types.Unalias(t).(*types.TypeParam); ok {
		return false // it may be an int
	}
	if !st.cls.Shareable(t) {
		return st.leadsBy(t, useShared) != 0
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	return errorType(t) || isContainer(t)
}

// isWhole reports whether t is the type of an error, or of a pointer to a container, and not only of something that has one in it,
// like a parser that collects errors.
func (st *state) isWhole(t types.Type) bool {
	return errorType(t) || st.cls.Shareable(t) && st.isOpaque(t)
}

func isContainer(t types.Type) bool {
	switch kinds.QualifiedName(t) {
	case "sync.Map", atomicPkg + ".Pointer", atomicPkg + ".Value":
		return true
	}
	return false
}

func errorType(t types.Type) bool {
	return types.Implements(t, types.Universe.Lookup("error").Type().Underlying().(*types.Interface))
}

// containerPuts are the methods of containers that put their arguments in the receiver.
var containerPuts = []string{"CompareAndSwap", "LoadOrStore", "Put", "Store", "Swap"}

// putsInContainer reports whether fn is one of containerPuts, of sync.Map, sync.Pool, atomic.Pointer or atomic.Value.
func putsInContainer(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Signature().Recv() == nil || methodBehind(fn) != nil || !slices.Contains(containerPuts, obj.Name()) {
		return false
	}
	p, ok := types.Unalias(obj.Signature().Recv().Type()).(*types.Pointer)
	return ok && (isContainer(p.Elem()) || kinds.QualifiedName(p.Elem()) == "sync.Pool")
}

// partOf returns the value that v is a part of, is read from, or is another type of, or nil.
func partOf(v ssa.Value) ssa.Value {
	switch x := v.(type) {
	case *ssa.FieldAddr:
		return x.X
	case *ssa.IndexAddr:
		return x.X
	case *ssa.UnOp:
		return x.X
	case *ssa.Field:
		return x.X
	case *ssa.Index:
		return x.X
	case *ssa.Lookup:
		return x.X
	case *ssa.Slice:
		return x.X
	case *ssa.TypeAssert:
		return x.X
	case *ssa.ChangeType:
		return x.X
	case *ssa.ChangeInterface:
		return x.X
	case *ssa.MakeInterface:
		return x.X
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.TypeAssert, *ssa.Lookup, *ssa.UnOp:
			return t
		case *ssa.Next:
			return t.Iter.(*ssa.Range).X
		}
	}
	return nil
}

// outer returns what v, a parameter or captured variable of a literal that is looked at in place, is outside of it, or nil.
func (c *contents) outer(v ssa.Value) ssa.Value {
	switch x := v.(type) {
	case *ssa.Parameter:
		return c.g.inlinedArgs[x]
	case *ssa.FreeVar:
		return c.g.inlinedBindings[x]
	}
	return nil
}

// root returns the value that v is a part of, or is read from.
func (c *contents) root(v ssa.Value) ssa.Value {
	for {
		next := partOf(v)
		if next == nil {
			next = c.outer(v)
		}
		if next == nil {
			return v
		}
		v = next
	}
}

// holds reports whether v is, or leads into, the memory.
func (c *contents) holds(v ssa.Value) bool {
	if _, ok := c.root(v).(*ssa.Global); ok {
		return false // the graph has what holds some of the memory in the same region
	}
	for v != nil {
		if n := c.g.val(v); n != nil && c.nodes[n.Find()] || c.held[v] {
			return true
		}
		if next := partOf(v); next != nil {
			v = next
		} else {
			v = c.outer(v)
		}
	}
	return false
}

// bit returns the bit of flow for v, a parameter or captured variable of g.fn, or 0.
func (c *contents) bit(v ssa.Value) uint64 {
	switch x := v.(type) {
	case *ssa.Parameter:
		if x.Parent() == c.g.fn {
			return 1 << slices.Index(c.g.fn.Params, x)
		}
	case *ssa.FreeVar:
		if x.Parent() == c.g.fn {
			return 1 << (len(c.g.fn.Params) + slices.Index(c.g.fn.FreeVars, x))
		}
	}
	return 0
}

func (c *contents) hold(v ssa.Value) {
	c.held[v] = true
	if n := c.g.val(v); n != nil {
		maps.Copy(c.nodes, c.g.region(n))
	}
}

// operands returns the function with a body that ins calls, or makes a literal of, and what it is given, in the order
// of flow. What is not known is nil.
func operands(ins ssa.Instruction) (*ssa.Function, []ssa.Value) {
	var fn *ssa.Function
	var args, captured []ssa.Value
	switch x := ins.(type) {
	case *ssa.MakeClosure:
		fn, captured = x.Fn.(*ssa.Function), x.Bindings
		args = make([]ssa.Value, len(fn.Params))
	case ssa.CallInstruction:
		fn, args = x.Common().StaticCallee(), x.Common().Args
		if mc, ok := x.Common().Value.(*ssa.MakeClosure); ok {
			captured = mc.Bindings
		}
	}
	if fn = canonicalBodyFn(fn); fn == nil {
		return nil, nil
	}
	if m := methodBehind(fn); m != nil {
		return operandsOf(canonicalBodyFn(m), slices.Concat(captured, args)) // a bound method has captured its receiver
	}
	return operandsOf(fn, slices.Concat(args, captured))
}

func operandsOf(fn *ssa.Function, ops []ssa.Value) (*ssa.Function, []ssa.Value) {
	if len(fn.Blocks) == 0 || len(ops) != len(fn.Params)+len(fn.FreeVars) {
		return nil, nil
	}
	return fn, ops
}

// puts looks for what ins puts in the memory.
func (c *contents) puts(ins ssa.Instruction) {
	if c.fr != nil && c.fr.isAfter(c.g, ins) {
		return // that is for sharedFrozen
	}
	switch x := ins.(type) {
	case *ssa.Store:
		if c.holds(x.Addr) && !onlyPrinted(x) {
			c.take(x.Val)
		}
	case *ssa.MapUpdate:
		if c.holds(x.Map) {
			c.take(x.Key)
			c.take(x.Value)
		}
	case *ssa.Send:
		if c.holds(x.Chan) {
			c.take(x.X)
		}
	case *ssa.Select:
		for _, s := range x.States {
			if s.Send != nil && c.holds(s.Chan) {
				c.take(s.Send)
			}
		}
	case *ssa.MakeClosure, ssa.CallInstruction:
		if call, ok := ins.(ssa.CallInstruction); ok {
			cc := call.Common()
			b, _ := cc.Value.(*ssa.Builtin)
			switch callee := cc.StaticCallee(); {
			case b != nil && b.Name() == "copy" && c.holds(cc.Args[0]):
				c.takeElems(cc.Args[1])
			case putsInContainer(callee) && c.holds(cc.Args[0]):
				for _, a := range cc.Args[1:] {
					c.take(a)
				}
			case isErrorsAs(callee) && c.holds(cc.Args[1]):
				c.take(cc.Args[0])
			}
		}
		fn, ops := operands(ins)
		for i, op := range ops {
			if op != nil && c.holds(op) {
				c.apply(c.st.flowOf(flowKey{fn, i}), ops)
			}
		}
	}
}

// onlyPrinted reports whether x puts a value that is no error in the arguments of a call like fmt.Errorf(f, x): what that
// returns has the errors, and only the text of the others.
func onlyPrinted(x *ssa.Store) bool {
	elem, ok := x.Addr.(*ssa.IndexAddr)
	if !ok {
		return false
	}
	args, ok := elem.X.(*ssa.Alloc)
	if !ok || args.Comment != "varargs" || !isInterface(elem.Type().(*types.Pointer).Elem()) {
		return false
	}
	switch v := x.Val.(type) {
	case *ssa.MakeInterface:
		return !errorType(v.X.Type())
	case *ssa.ChangeInterface:
		return !errorType(v.X.Type())
	}
	return !errorType(x.Val.Type())
}

// apply takes note of what a function does that is given ops and has the flow f.
func (c *contents) apply(f flow, ops []ssa.Value) {
	c.out = c.out || f.out
	for i, op := range ops {
		if f.from>>i&1 != 0 && op != nil {
			if _, ok := c.root(op).(*ssa.Global); !ok || c.st.isWhole(op.Type()) { // what of a package variable it was is not known
				c.take(op)
			}
		}
		if f.to>>i&1 != 0 && op != nil {
			c.goesTo(op)
		}
	}
}

// take follows v, which is put in the memory, back to where it comes from.
func (c *contents) take(v ssa.Value) {
	if c.seen[v] || c.st.leadsBy(v.Type(), useShared) == 0 {
		return
	}
	c.seen[v] = true
	n := c.g.val(v)
	known := n != nil && c.start[n.Find()] // validateFrozenFuncs and validateFrozenLocals look at it
	switch x := v.(type) {
	case *ssa.Const, *ssa.Function:
		return
	case *ssa.Phi:
		for _, e := range x.Edges {
			c.take(e)
		}
		return
	case *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.TypeAssert, *ssa.Slice:
		c.take(partOf(v))
		return
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice:
		c.made(v, known)
		return
	case *ssa.UnOp:
		if c.holds(x.X) {
			return
		}
		// What a literal captured is a value of the function around it.
		if vals, ok := c.st.loadedLocal(c.g, x); ok && len(vals) > 0 && c.bit(c.root(x)) == 0 {
			for _, v := range vals {
				c.take(v)
			}
			return
		}
	}
	switch x := c.root(v).(type) {
	case *ssa.Global:
		if c.st.isOpaque(v.Type()) && !known && !c.st.isSentinel(x, v.Type()) {
			c.out = true
		}
	case *ssa.Parameter, *ssa.FreeVar:
		if c.st.isOpaque(v.Type()) && !known {
			c.from |= c.bit(x)
		}
	case *ssa.Call:
		c.result(x, 0, v, known)
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			c.result(call, x.Index, v, known)
		}
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeChan:
		if load, ok := v.(*ssa.UnOp); ok && load.X == x {
			c.held[x] = true // a copy of all that is in it
		}
		for _, s := range storedHere(x) {
			if s.field == fieldOf(v) {
				c.take(s.val)
			}
		}
	}
}

// made takes note that v, which g makes or gets from a function, is in the memory. Where else v goes counts if
// isWhole holds for its type.
func (c *contents) made(v ssa.Value, known bool) {
	c.hold(v)
	if !known && c.st.isWhole(v.Type()) {
		c.put = append(c.put, v)
	}
}

// result is take for v, which is result i of the call, or is read from it.
func (c *contents) result(call *ssa.Call, i int, v ssa.Value, known bool) {
	if b, ok := call.Call.Value.(*ssa.Builtin); ok {
		if b.Name() == "append" {
			c.take(call.Call.Args[0])
			c.takeElems(call.Call.Args[1])
		}
		return
	}
	if obj := ssaFuncObj(call.Call.StaticCallee()); obj != nil && obj.Pkg() != nil && (obj.Pkg().Path() == "errors" || obj.FullName() == "fmt.Errorf") {
		args := call.Call.Args
		if wrapped, ok := wrappedBy(&call.Call); ok && obj.Name() == "Errorf" {
			args = wrapped
		}
		for _, a := range args {
			c.take(a)
		}
	}
	c.made(v, known)
	if fn, ops := operands(call); fn != nil {
		c.apply(c.st.flowOf(flowKey{fn, -1 - i}), ops)
	}
}

// takeElems is take for the elements of v, a slice or a string that is copied.
func (c *contents) takeElems(v ssa.Value) {
	if s, ok := v.Type().Underlying().(*types.Slice); ok && c.st.leadsBy(s.Elem(), useShared) != 0 {
		c.take(v)
	}
}

// wrappedBy returns what cc, a call of fmt.Errorf, puts in its result: the arguments of the verbs %w. Of the others it has
// the text. ok is false if that is not known, as for a format that is not constant.
func wrappedBy(cc *ssa.CallCommon) (wrapped []ssa.Value, ok bool) {
	if len(cc.Args) != 2 {
		return nil, false
	}
	format, ok := cc.Args[0].(*ssa.Const)
	if !ok || format.Value == nil || format.Value.Kind() != constant.String {
		return nil, false
	}
	text := constant.StringVal(format.Value)
	if !strings.Contains(text, "w") {
		return nil, true
	}
	verbs, ok := formatVerbs(text)
	if !ok {
		return nil, false
	}
	if !slices.Contains(verbs, 'w') {
		return nil, true
	}
	slice, ok := cc.Args[1].(*ssa.Slice)
	if !ok {
		return nil, false
	}
	args, ok := slice.X.(*ssa.Alloc)
	if !ok || args.Comment != "varargs" {
		return nil, false
	}
	for _, ref := range *args.Referrers() {
		elem, ok := ref.(*ssa.IndexAddr)
		if !ok {
			continue
		}
		i, ok := elem.Index.(*ssa.Const)
		if !ok {
			return nil, false
		}
		if n := int(i.Int64()); n >= len(verbs) || verbs[n] != 'w' {
			continue
		}
		for _, ref := range *elem.Referrers() {
			if s, ok := ref.(*ssa.Store); ok {
				wrapped = append(wrapped, s.Val)
			}
		}
	}
	return wrapped, true
}

// formatVerbs returns the verb for each argument of a format of package fmt. ok is false if the arguments are not taken
// in order, one for each verb (%[1]d, %*d).
func formatVerbs(format string) (verbs []rune, ok bool) {
	inVerb := false
	for _, r := range format {
		switch {
		case !inVerb:
			inVerb = r == '%'
		case r == '[' || r == '*':
			return nil, false
		case strings.ContainsRune("+-# 0123456789.", r):
		default:
			if inVerb = false; r != '%' {
				verbs = append(verbs, r)
			}
		}
	}
	return verbs, true
}

// fieldStore is a value that is stored in a field, or in no field if that is -1.
type fieldStore struct {
	field int
	val   ssa.Value
}

// fieldOf returns the field that v is, or is read from, or -1.
func fieldOf(v ssa.Value) int {
	for ; v != nil; v = partOf(v) {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			return x.Field
		case *ssa.Field:
			return x.Field
		}
	}
	return -1
}

// storedHere returns what is stored in, or sent on, what v points to or is, by this name of it.
func storedHere(v ssa.Value) (out []fieldStore) {
	seen := map[ssa.Value]bool{}
	var look func(ssa.Value)
	look = func(v ssa.Value) {
		if seen[v] {
			return
		}
		seen[v] = true
		add := func(vals ...ssa.Value) {
			for _, val := range vals {
				out = append(out, fieldStore{fieldOf(v), val})
			}
		}
		for _, ref := range *v.Referrers() {
			switch x := ref.(type) {
			case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.Phi:
				look(x.(ssa.Value))
			case *ssa.Store:
				if x.Addr == v {
					add(x.Val)
				}
			case *ssa.MapUpdate:
				if x.Map == v {
					add(x.Key, x.Value)
				}
			case *ssa.Send:
				if x.Chan == v {
					add(x.X)
				}
			}
		}
	}
	look(v)
	return out
}

// leaves looks where v goes, which is in the memory, or is a variable or an array that has something of it in it if
// content is not set.
func (c *contents) leaves(v ssa.Value, content bool) {
	_, several := v.Type().(*types.Tuple)
	if c.walk[v] || v.Referrers() == nil || content && !several && !c.st.isOpaque(v.Type()) {
		return
	}
	c.walk[v] = true
	for _, ref := range *v.Referrers() {
		switch x := ref.(type) {
		case *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.TypeAssert, *ssa.Phi, *ssa.Extract, *ssa.Field,
			*ssa.Index, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.Lookup:
			c.leaves(x.(ssa.Value), content)
		case *ssa.UnOp:
			c.leaves(x, true)
		case *ssa.Store:
			if content && x.Addr == v {
				c.write(x)
			}
			if content && x.Val == v {
				c.goesTo(x.Addr)
			}
		case *ssa.MapUpdate:
			if content && x.Map == v {
				c.write(x)
			} else if content {
				c.goesTo(x.Map)
			}
		case *ssa.Send:
			if x.X == v {
				c.goesTo(x.Chan)
			}
		case *ssa.MakeClosure:
			c.runs(x, v)
		case ssa.CallInstruction:
			if _, ok := v.Type().Underlying().(*types.Slice); ok || content {
				c.givenTo(x, v)
			}
		}
	}
}

// write takes note of a write to something in the memory. Before a value is frozen or returned that does no harm.
func (c *contents) write(ins ssa.Instruction) {
	c.writes = true
	c.out = c.out || c.fr != nil && c.fr.isAfter(c.g, ins)
}

// goesTo takes note that something in the memory is stored in, or sent on, dst too.
func (c *contents) goesTo(dst ssa.Value) {
	switch x := c.root(dst).(type) {
	case *ssa.Global:
		c.out = true
	case *ssa.Parameter, *ssa.FreeVar:
		if !c.held[x] {
			c.to |= c.bit(x)
		}
	case *ssa.Alloc:
		if _, ok := x.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct); !ok && !c.holds(x) {
			c.leaves(x, false)
		}
	}
}

// givenTo is leaves for a call that is given v.
func (c *contents) givenTo(call ssa.CallInstruction, v ssa.Value) {
	cc := call.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		if res, ok := call.(*ssa.Call); ok && b.Name() == "append" {
			c.leaves(res, false)
		}
		return
	}
	if putsInContainer(cc.StaticCallee()) && cc.Args[0] != v {
		c.goesTo(cc.Args[0])
	}
	c.runs(call, v)
}

// runs takes note of what the function that ins calls, or makes a literal of, does with v.
func (c *contents) runs(ins ssa.Instruction, v ssa.Value) {
	fn, ops := operands(ins)
	_, started := ins.(*ssa.Go)
	if mc, ok := ins.(*ssa.MakeClosure); ok {
		started = slices.ContainsFunc(*mc.Referrers(), func(ref ssa.Instruction) bool { _, ok := ref.(*ssa.Go); return ok })
	}
	for i, op := range ops {
		if op != v {
			continue
		}
		f := c.st.flowOf(flowKey{fn, i})
		c.out = c.out || f.out || started && f.writes && !waitsOrLocks(ins.Parent())
		for k, op := range ops {
			if f.to>>k&1 != 0 && op != nil {
				c.goesTo(op)
			}
		}
		if f.writes {
			c.write(ins)
		}
	}
}

// isSentinel reports whether an error, a value of type t, that is read from the package variable gl is taken for one that is
// only compared and printed: gl is only written where it is declared and in init functions, and is not seen to have an error of a type that the
// package writes. Of another package nothing is seen.
func (st *state) isSentinel(gl *ssa.Global, t types.Type) bool {
	if st.notSentinels == nil {
		st.findSentinels()
	}
	return errorType(t) && !st.notSentinels[gl]
}

func (st *state) findSentinels() {
	st.notSentinels = map[*ssa.Global]bool{}
	written := map[types.Object]bool{}
	inits := []*ssa.Function{st.ssa.Pkg.Func("init")}
	for _, fn := range st.fns {
		if isInit(fn) {
			inits = append(inits, fn) // no goroutine of a caller runs yet
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			w, _ := writeOf(ins)
			for v := w.addr; v != nil; v = partOf(v) {
				switch x := v.(type) {
				case *ssa.Global:
					st.notSentinels[x] = true
				case *ssa.FieldAddr:
					if _, local := x.X.(*ssa.Alloc); !local {
						written[typeBehind(x.X.Type())] = true
					}
				}
			}
		})
	}
	for _, fn := range inits {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			s, ok := ins.(*ssa.Store)
			if !ok {
				return
			}
			gl, ok := s.Addr.(*ssa.Global)
			if !ok {
				return
			}
			v := s.Val
			if mi, ok := v.(*ssa.MakeInterface); ok {
				v = mi.X
			}
			if t := typeBehind(v.Type()); t != nil && written[t] {
				st.notSentinels[gl] = true
			}
		})
	}
}

// typeBehind returns the name of the type that t is, or points to, or nil.
func typeBehind(t types.Type) types.Object {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Origin().Obj()
	}
	return nil
}

// ErrorsFact names the methods that are seen to write their receiver, of the errors and contexts of a package and of all
// it imports. A method of an error is called with no type that says which it is, and the type need not be exported.
type ErrorsFact struct{ Methods []string }

// AFact marks ErrorsFact as an analysis fact.
func (*ErrorsFact) AFact() {}

func (f *ErrorsFact) String() string { return "errors written by " + strings.Join(f.Methods, ", ") }

// GobEncode writes the names, which have no space in them.
func (f *ErrorsFact) GobEncode() ([]byte, error) { return []byte(strings.Join(f.Methods, " ")), nil }

// GobDecode reads what GobEncode wrote.
func (f *ErrorsFact) GobDecode(data []byte) error {
	f.Methods = strings.Fields(string(data))
	if len(f.Methods) == 0 || strings.Join(f.Methods, " ") != string(data) {
		return errors.New("corrupt ErrorsFact")
	}
	return nil
}

// calledByStd are the methods of an error that the functions of a package (errorEffect) call.
var calledByStd = map[string][]string{
	"errors":   {"As", "Is", "Unwrap"},
	"fmt":      {"Error", "Format", "GoString"},
	"log":      {"Error", "Format", "GoString"},
	"log/slog": {"Error", "Format", "GoString", "LogValue", "MarshalJSON", "MarshalText"},
}

// errorMethodsWrite reports whether a method with one of the names, of an error or a context of this package or one it
// imports, directly or not, is seen to write its receiver.
func (st *state) errorMethodsWrite(names ...string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return st.writingMethods[n] })
}

// findWritingMethods is for errorMethodsWrite, and exports what it finds. It is called once the summaries are there.
func (st *state) findWritingMethods() {
	pkg := st.pass.Pkg
	if isStdPath(pkg.Path()) {
		return
	}
	found := map[string]bool{}
	for _, p := range pkg.Imports() {
		var f ErrorsFact
		if st.pass.ImportPackageFact(p, &f) {
			for _, m := range f.Methods {
				found[m] = true
			}
		}
	}
	for _, obj := range st.pass.TypesInfo.Defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || tn.IsAlias() || types.IsInterface(tn.Type()) || !isErrorOrContext(tn.Type()) {
			continue
		}
		for _, sel := range typeutil.IntuitiveMethodSet(tn.Type(), nil) {
			m := sel.Obj().(*types.Func)
			asks := m.Signature().Params().Len() == 0 && m.Signature().Results().Len() > 0
			if found[m.Name()] || !asks && !slices.Contains([]string{"As", "Format", "Is"}, m.Name()) {
				continue
			}
			if fn := st.ssa.Pkg.Prog.FuncValue(m.Origin()); fn != nil && len(fn.Blocks) > 0 && st.flowOf(flowKey{fn, 0}).writes {
				found[m.Name()] = true
			}
		}
	}
	if st.writingMethods = found; len(found) > 0 {
		st.pass.ExportPackageFact(&ErrorsFact{Methods: slices.Sorted(maps.Keys(found))})
	}
}

// isErrorOrContext reports whether t or *t is an error or a context.Context.
func isErrorOrContext(t types.Type) bool {
	p := types.NewPointer(t)
	done, _, _ := types.LookupFieldOrMethod(p, false, nil, "Done")
	deadline, _, _ := types.LookupFieldOrMethod(p, false, nil, "Deadline")
	return errorType(p) || done != nil && deadline != nil
}
