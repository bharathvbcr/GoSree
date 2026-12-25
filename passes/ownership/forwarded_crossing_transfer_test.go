package ownership_test

import (
	"strings"
	"testing"
)

func TestForwardedIsoHelperReportsCallerUseAfter(t *testing.T) {
	src := `package p

type Job struct{ ID int }

//gosree:iso j
func take(j *Job) { go func() { j.ID++ }() }

func apply(f func(*Job), j *Job) { f(j) }

func applyG[T any](f func(T), v T) { f(v) }

func viaFuncValue() {
	j := &Job{}
	apply(take, j)
	j.ID = 1
}

func viaGeneric() {
	j := &Job{}
	applyG(take, j)
	j.ID = 1
}
`
	safe003 := advDiagLines(t, src, "SAFE003")
	if len(safe003) != 2 {
		t.Fatalf("want 2 SAFE003 diagnostics (viaFuncValue and viaGeneric), got %d: %v", len(safe003), safe003)
	}
	safe002 := advDiagLines(t, src, "SAFE002")
	if len(safe002) != 0 {
		t.Fatalf("want 0 SAFE002 diagnostics inside apply/applyG, got %d: %v", len(safe002), safe002)
	}
}

func TestMultiHopForwardedIsoHelperReportsCallerUseAfter(t *testing.T) {
	src := `package p

type Job struct{ ID int }

//gosree:iso j
func take(j *Job) { go func() { j.ID++ }() }

func hop1(f func(*Job), j *Job) { f(j) }

func hop2(f func(*Job), j *Job) { hop1(f, j) }

func caller() {
	j := &Job{}
	hop2(take, j)
	j.ID = 1
}
`
	safe003 := advDiagLines(t, src, "SAFE003")
	if len(safe003) != 1 {
		t.Fatalf("want 1 SAFE003 diagnostic for multi-hop forwarding, got %d: %v", len(safe003), safe003)
	}
	safe002 := advDiagLines(t, src, "SAFE002")
	if len(safe002) != 0 {
		t.Fatalf("want 0 SAFE002 diagnostics inside hop1/hop2, got %d: %v", len(safe002), safe002)
	}
}

func TestForwardedUnknownOrPlainLeakTargetDoesNotTransfer(t *testing.T) {
	src := `package p

type Job struct{ ID int }

type Box struct{ J *Job }

func apply(f func(*Job), j *Job) { f(j) }

func callerUnknown(f func(*Job)) {
	j := &Job{}
	apply(f, j)
	j.ID = 1
}

func callerPlainLeak(b *Box) {
	j := &Job{}
	apply(func(x *Job) { b.J = x }, j)
	j.ID = 1
}
`
	safe003 := advDiagLines(t, src, "SAFE003")
	if len(safe003) != 0 {
		t.Fatalf("want 0 SAFE003 diagnostics for unknown or plain-leak forwarded targets, got %d: %v", len(safe003), safe003)
	}
}

func TestUnannotatedCleanupHelperReportsCallerUseAfter(t *testing.T) {
	src := `package p

import "runtime"

type Job struct{ ID int }

func attach(j *Job) {
	k := new([64]byte)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0)
}

func caller() {
	j := &Job{}
	attach(j)
	j.ID = 1
}
`
	safe003 := advDiagLines(t, src, "SAFE003")
	if len(safe003) != 1 {
		t.Fatalf("want 1 SAFE003 diagnostic in caller after attach(j), got %d: %v", len(safe003), safe003)
	}
	safe002 := advDiagLines(t, src, "SAFE002")
	if len(safe002) != 1 {
		t.Fatalf("want 1 SAFE002 diagnostic inside attach, got %d: %v", len(safe002), safe002)
	}
}

func TestBorrowPassedToCrossingHelperReportsSingleCAP003(t *testing.T) {
	src := `package p

import "runtime"

type Job struct{ ID int }

func attach(j *Job) {
	k := new([64]byte)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0)
}

func crossAny[T any](v T) {
	go func() { _ = v }()
}

//gosree:mub j
func directBorrow(j *Job) {
	attach(j)
}

//gosree:mub j
func closureBorrow(j *Job) {
	crossAny(func() { j.ID++ })
}
`
	cap003 := advDiagLines(t, src, "CAP003")
	if len(cap003) != 2 {
		t.Fatalf("want exactly 2 CAP003 diagnostics (one per caller, no duplicates), got %d: %v", len(cap003), cap003)
	}
	for _, line := range cap003 {
		if !strings.Contains(line, "stack-scoped borrow 'j'") {
			t.Errorf("unexpected CAP003 message: %s", line)
		}
	}
}
