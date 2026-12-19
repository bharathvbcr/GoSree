package errcheck_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/errcheck"
)

// TestNamedResultErrorLoopZeroUnsited verifies that synthetic local-cell loads in
// named-result error loops do not emit unsited ERR003 findings (Summary.FindingsUnsited == 0).
func TestNamedResultErrorLoopZeroUnsited(t *testing.T) {
	const src = `package namedloop

import "errors"

func step(i int) error {
	if i == 3 {
		return errors.New("boom")
	}
	return nil
}

func run(n int) (err error) {
	for i := 0; i < n; i++ {
		if err = step(i); err != nil {
			return err
		}
	}
	return nil
}

func runDeferred(n int) (err error) {
	defer func() {
		if err != nil {
			_ = err
		}
	}()
	for i := 0; i < n; i++ {
		err = step(i)
		if err != nil {
			return
		}
	}
	return nil
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"namedloop/namedloop.go": src,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, errcheck.Analyzer, "namedloop")
	if len(results) == 0 {
		t.Fatal("expected analysis result")
	}
	summary, ok := results[0].Result.(*errcheck.Summary)
	if !ok || summary == nil {
		t.Fatalf("unexpected summary result: %#v", results[0].Result)
	}
	if summary.FindingsUnsited != 0 {
		t.Fatalf("FindingsUnsited = %d, want 0", summary.FindingsUnsited)
	}
}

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
