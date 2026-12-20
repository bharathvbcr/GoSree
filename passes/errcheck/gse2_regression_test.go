package errcheck_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/errcheck"
)

// TestCrossPackageBoxedAnyTypedNil verifies FuncFact.MayReturnBoxedNilConcrete propagates
// interprocedural any-boxed concrete error pointer nilness across package boundaries.
func TestCrossPackageBoxedAnyTypedNil(t *testing.T) {
	const helperSrc = `package helper

type MyErr struct{ Code int }

func (e *MyErr) Error() string { return "my err" }

func HideMayNil(ok bool) any {
	var e *MyErr
	if !ok {
		e = &MyErr{Code: 500}
	}
	return e
}

func HideAlwaysNonNil() any {
	return &MyErr{Code: 200}
}

func HidePlainInt() any {
	return 42
}
`
	const callerSrc = `package caller

import "helper"

func bad(ok bool) error {
	a := helper.HideMayNil(ok)
	err, _ := a.(error) // want "ERR004"
	return err
}

func goodNonNil() error {
	a := helper.HideAlwaysNonNil()
	err, _ := a.(error)
	return err
}

func goodInt() error {
	a := helper.HidePlainInt()
	err, _ := a.(error)
	return err
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"helper/helper.go": helperSrc,
		"caller/caller.go": callerSrc,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, errcheck.Analyzer, "caller")
}
