package typednilany_callee

type MyErr struct{ Code int }

func (e *MyErr) Error() string { return "my error" }

// HideInAny returns a possibly-nil *MyErr boxed into `any`.
func HideInAny(ok bool) any { // want HideInAny:"may_return_typed_nil_any"
	var e *MyErr
	if !ok {
		e = &MyErr{Code: 1}
	}
	return e
}

// ChainHideInAny forwards the boxed possibly-nil *MyErr through another function.
func ChainHideInAny(ok bool) any { // want ChainHideInAny:"may_return_typed_nil_any"
	return HideInAny(ok)
}

// AlwaysNonNilInAny returns a fresh non-nil *MyErr boxed into `any`.
func AlwaysNonNilInAny() any {
	return &MyErr{Code: 2}
}

// GuardedInAny only returns *MyErr when non-nil, otherwise untyped nil.
func GuardedInAny(ok bool) any {
	var e *MyErr
	if !ok {
		e = &MyErr{Code: 3}
	}
	if e != nil {
		return e
	}
	return nil
}
