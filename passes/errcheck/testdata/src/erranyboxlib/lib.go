package erranyboxlib

type CustomErr struct{ Code int }

func (e *CustomErr) Error() string { return "custom error" }

// MayNilInAny returns a *CustomErr boxed into any that may be nil.
func MayNilInAny(ok bool) any { // want MayNilInAny:"may_return_boxed_nil_concrete_err"
	var e *CustomErr
	if !ok {
		e = &CustomErr{Code: 500}
	}
	return e
}

// AlwaysNonNilInAny returns a freshly allocated *CustomErr boxed into any.
func AlwaysNonNilInAny() any {
	return &CustomErr{Code: 200}
}

// GuardedInAny guards e != nil before returning it as any.
func GuardedInAny(ok bool) any {
	var e *CustomErr
	if !ok {
		e = &CustomErr{Code: 404}
	}
	if e != nil {
		return e
	}
	return nil
}
