package erranyboxuse

import "erranyboxlib"

func crossPkgLaunder(ok bool) error {
	a := erranyboxlib.MayNilInAny(ok)
	err, _ := a.(error) // want "ERR004"
	return err
}

func crossPkgNonNil() error {
	a := erranyboxlib.AlwaysNonNilInAny()
	err, _ := a.(error)
	return err
}

func crossPkgGuarded(ok bool) error {
	a := erranyboxlib.GuardedInAny(ok)
	err, _ := a.(error)
	return err
}
