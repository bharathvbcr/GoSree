package ownership

import (
	"go/constant"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// What functions of the standard library do by reflection with the values in their ...any, which no summary says:
//
//	fmt.Sscan(v, &s.limit)           // writes s.limit
//	fmt.Fprintln(w, s.conf)          // calls s.conf.String, which may write
//	reflect.ValueOf(&s.n).Elem().SetInt(3)

// reflected tells an accessSearch of what the function obj, which ins calls with args, writes by reflection in what it
// is given, or by the methods of it that it calls.
func (s *seenSearch) reflected(f *seenFrame, ins ssa.CallInstruction, obj *types.Func, to *seenFrame, args []ssa.Value) {
	if len(args) == 0 {
		return
	}
	name, last := obj.Name(), args[len(args)-1]
	if obj.Pkg().Path() == "reflect" {
		if name == "Copy" || recvNamed(obj, "Value") && (strings.HasPrefix(name, "Set") || name == "Clear" || name == "Grow") {
			s.fill(ins, reflectedFrom(args[0]), s.reach(f, args[0], 0))
		}
		return
	}
	sig := obj.Signature()
	list := sig.Variadic() && isAnyList(sig.Params().At(sig.Params().Len()-1).Type())
	if list && fillsAny(name) && (isStdPath(obj.Pkg().Path()) || s.st.summary(to.fn).writes(len(args)-1)) {
		for _, v := range formatOperands(last, ins) {
			if isPointer(v.Type()) {
				s.fill(ins, v, s.reach(f, v, 0))
			}
		}
	}
	by := methodsCalledBy(obj)
	if by == nil {
		return
	}
	if !list {
		s.callsMethods(f, ins, last, by)
		return
	}
	format := ""
	if n := len(args); n > 1 && strings.HasSuffix(name, "f") {
		if c, ok := args[n-2].(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.String {
			format = constant.StringVal(c.Value)
		}
	}
	for i, v := range formatOperands(last, ins) {
		of := by
		if by.fmt {
			switch verb := verbOf(format, i); {
			case verb == "#v":
				of = &reflectedCalls{fmt: true, methods: []string{"Format", "GoString"}}
			case verb != "" && !strings.Contains("vsqxX", verb):
				of = &reflectedCalls{fmt: true, methods: []string{"Format"}}
			}
		}
		s.callsMethods(f, ins, v, of)
	}
}

// fill takes note that the call ins fills in v, which leads to the shared memory name.
func (s *seenSearch) fill(ins ssa.CallInstruction, v ssa.Value, name string) {
	if !s.counts(name) || s.st.acceptedWrite(ins) {
		return
	}
	if _, guarded := s.st.slotOf(v); !guarded {
		s.each(seenAccess{ins, v, true, s.under})
	}
}

// reflectedFrom returns what reflect.ValueOf was given for v, or v if that is not seen.
func reflectedFrom(v ssa.Value) ssa.Value {
	for at := v; ; {
		c, ok := at.(*ssa.Call)
		if !ok || len(c.Call.Args) == 0 {
			return v
		}
		obj := ssaFuncObj(c.Call.StaticCallee())
		if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "reflect" {
			return v
		}
		if at = c.Call.Args[0]; obj.Name() == "ValueOf" {
			if b, ok := at.(*ssa.MakeInterface); ok {
				return b.X
			}
			return at
		}
	}
}

// reflectedCalls are the methods that a function calls of a value that it is given as an any: the first of them that the
// value has. Where it has none, that is asked of what the value holds.
type reflectedCalls struct {
	methods []string
	fmt     bool // of what a value holds, package fmt does not follow the pointers
}

func methodsCalledBy(obj *types.Func) *reflectedCalls {
	name := obj.Name()
	printed := &reflectedCalls{methods: []string{"Format", "Error", "String"}, fmt: true}
	switch obj.Pkg().Path() {
	case "fmt":
		if strings.Contains(name, "rint") || strings.HasPrefix(name, "Append") || name == "Errorf" {
			return printed
		}
	case "log":
		if strings.HasPrefix(name, "Print") || strings.HasPrefix(name, "Fatal") || strings.HasPrefix(name, "Panic") {
			return printed
		}
	case "log/slog":
		if sig := obj.Signature(); sig.Variadic() && isAnyList(sig.Params().At(sig.Params().Len()-1).Type()) {
			return &reflectedCalls{methods: []string{"LogValue", "MarshalText", "Format", "Error", "String"}, fmt: true}
		}
	case "encoding/json":
		if strings.HasPrefix(name, "Marshal") || name == "Encode" {
			return &reflectedCalls{methods: []string{"MarshalJSON", "MarshalText"}}
		}
	}
	return nil
}

// verbOf returns the verb that format has for argument i, "#v" for that, or "" if it is not known.
func verbOf(format string, i int) string {
	if strings.ContainsAny(format, "*[") {
		return ""
	}
	for {
		_, rest, ok := strings.Cut(format, "%")
		if !ok {
			return ""
		}
		verb := strings.TrimLeft(rest, "+-# 0123456789.")
		if verb == "" {
			return ""
		}
		format = verb[1:]
		if verb[0] == '%' {
			continue
		}
		if i--; i < 0 {
			if verb[0] == 'v' && strings.Contains(rest[:len(rest)-len(verb)], "#") {
				return "#v"
			}
			return verb[:1]
		}
	}
}

// callsMethods looks for a write in the methods that by names of v and of what it holds.
func (s *seenSearch) callsMethods(f *seenFrame, ins ssa.CallInstruction, v ssa.Value, by *reflectedCalls) {
	if b, ok := v.(*ssa.MakeInterface); ok {
		v = b.X
	}
	t := v.Type()
	if isInterface(t) {
		if t = s.held(f, v); t == nil {
			return
		}
	}
	by.each(t, func(recv types.Type, name string, loads int) {
		m := s.st.methodOf(recv, s.st.pass.Pkg, name)
		if m == nil {
			return
		}
		in := make([]seenValue, max(len(m.Params), 1))
		if in[0] = s.pointsAt(f, v, loads); in[0].at == "" && in[0].behind == "" && in[0].deep == "" {
			return
		}
		to := s.enter(&seenFunc{fn: m}, in)
		if len(to.fn.Blocks) > 0 && s.st.followable(to.fn) {
			s.walk(to)
		} else if s.st.surelyWrites(to.fn, 0) {
			s.fill(ins, v, in[0].at)
		}
	})
}

// each calls visit for the methods that are called of a value of type t: name of a value of type recv, which is loaded so
// many times through the first.
func (by *reflectedCalls) each(t types.Type, visit func(recv types.Type, name string, loads int)) {
	seen := map[types.Type]bool{}
	var walk func(t types.Type, loads int, top, addressed bool)
	walk = func(t types.Type, loads int, top, addressed bool) {
		t = types.Unalias(t)
		if seen[t] || isInterface(t) {
			return
		}
		seen[t] = true
		methods := types.NewMethodSet(t)
		for _, name := range by.methods {
			if methods.Lookup(nil, name) != nil {
				visit(t, name, loads)
				return
			}
			// Package json takes the address where it can.
			if p := types.NewPointer(t); addressed && !by.fmt && types.NewMethodSet(p).Lookup(nil, name) != nil {
				visit(p, name, max(loads-1, 0))
				return
			}
		}
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			if !by.fmt || top && composedOfOthers(u.Elem()) {
				walk(u.Elem(), loads+1, false, true)
			}
		case *types.Slice:
			walk(u.Elem(), loads+1, false, true)
		case *types.Array:
			walk(u.Elem(), loads, false, addressed)
		case *types.Map:
			walk(u.Key(), loads+1, false, false)
			walk(u.Elem(), loads+1, false, false)
		case *types.Struct:
			for f := range u.Fields() {
				if f.Exported() {
					walk(f.Type(), loads, false, addressed)
				}
			}
		}
	}
	walk(t, 0, true, false)
}

// composedOfOthers reports whether package fmt prints what a pointer to a t points to.
func composedOfOthers(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Struct, *types.Slice, *types.Array, *types.Map:
		return true
	}
	return false
}

func isAnyList(t types.Type) bool {
	s, ok := t.Underlying().(*types.Slice)
	return ok && types.Identical(s.Elem().Underlying(), emptyInterface)
}

// recvNamed reports whether fn is a method of a type of that name, or of a pointer to one.
func recvNamed(fn *types.Func, name string) bool {
	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}
	t := types.Unalias(recv.Type())
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Name() == name
}

// readsItself reports whether every method that package fmt may call of a value of type t only reads what the value
// leads to, as time.Duration.String does.
func (st *state) readsItself(t types.Type) bool {
	methods := types.NewMethodSet(t)
	return !slices.ContainsFunc([]string{"Error", "Format", "GoString", "String"}, func(name string) bool {
		if methods.Lookup(nil, name) == nil {
			return false
		}
		if !mayReferenceMemory(t) {
			return false // a number: the method has a copy
		}
		m := st.methodOf(t, st.pass.Pkg, name)
		return m == nil || st.paramEffect(m, 0, useShared)&(effectWrite|effectKeep|effectStart) != 0
	})
}
