package typednilany_caller

import "typednilany_callee"

func directCrossPkg(ok bool) error {
	a := typednilany_callee.HideInAny(ok)
	err, _ := a.(error) // want "ERR004"
	return err
}

func chainedCrossPkg(ok bool) error {
	a := typednilany_callee.ChainHideInAny(ok)
	err, _ := a.(error) // want "ERR004"
	return err
}

func nonNilCrossPkg() error {
	a := typednilany_callee.AlwaysNonNilInAny()
	err, _ := a.(error)
	return err
}

func guardedCrossPkg(ok bool) error {
	a := typednilany_callee.GuardedInAny(ok)
	err, _ := a.(error)
	return err
}
