package formal_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/formal"
)

func hasFaultKind(faults []formal.SafetyFault, want formal.SafetyFaultKind) bool {
	for _, f := range faults {
		if f.Kind == want {
			return true
		}
	}
	return false
}

// TestUncontractedOverridesConvictedAndContractedHooksRestoreSoundness proves both halves
// of the contracted function-hook model on GoSree's active concurrent container witnesses:
//  1. Under uncontracted stdlib overrides, all 3 active witness shapes typecheck yet exhibit
//     concrete torn 2-word slice OOB / torn 2-word interface type confusion /
//     concurrent map write crashes in the small-step concurrent operational semantics.
//  2. Under Contracted Function Hooks (`RegimeContractedHooks`), all 3 witnesses are
//     statically rejected at compile time with explicit capability diagnostics.
//
// Note: Speculative future-work hooks (`error` boxing and `context.CancelFunc`) are
// intentionally isolated in `specs/FGS/FutureWork.lean` and excluded from the active
// verified contract set because the Go analyzer does not currently enforce them.
func TestUncontractedOverridesConvictedAndContractedHooksRestoreSoundness(t *testing.T) {
	routerSliceTy := formal.TypeDesc{Name: "Router", SafeImm: false, FieldKind: formal.FieldSlice2Word}
	routeIfaceTy := formal.TypeDesc{Name: "Route", SafeImm: false, FieldKind: formal.FieldIface2Word}
	sessionMapTy := formal.TypeDesc{Name: "SessionMap", SafeImm: false, FieldKind: formal.FieldMap}

	witnesses := []struct {
		prog      formal.Program
		wantFault formal.SafetyFaultKind
	}{
		{
			// 1. `rs_torn_slice`: atomic.Pointer[Router] where Router.routes flips in place
			//    between 1-element slice (cap=1, len=1) and 4096-element slice (cap=4096, len=4096).
			//    Interleaving maint.cap=1 with full.len=4096 triggers `FaultTornSliceOOB`!
			prog: formal.Program{
				Name:        "rs_torn_slice",
				AtomicTypes: map[int]formal.TypeDesc{1: routerSliceTy},
				Main: []formal.Stmt{
					{Kind: formal.StmtAlloc, DstVar: "r0", AllocType: routerSliceTy, InitVal: formal.TwoWordValue{Word0: 4096, Word1: 4096}},
					{Kind: formal.StmtAtomicStore, AtomicCell: 1, SrcVar: "r0"},
					{
						Kind: formal.StmtSpawn,
						SpawnBody: []formal.Stmt{
							{Kind: formal.StmtAtomicLoad, AtomicCell: 1, DstVar: "rw"},
							{Kind: formal.StmtWriteField, SrcVar: "rw", WriteVal: formal.TwoWordValue{Word0: 1, Word1: 1}},
						},
					},
					{Kind: formal.StmtAtomicLoad, AtomicCell: 1, DstVar: "rr"},
					{Kind: formal.StmtReadField, SrcVar: "rr"},
				},
			},
			wantFault: formal.FaultTornSliceOOB,
		},
		{
			// 2. `rs_torn_iface`: atomic.Pointer[Route] where Route.codec flips in place
			//    between (*Plain, plainMark=0x5B) and (*Gzip, gzipMark=0x6A).
			//    Interleaving Gzip itab (0x6A) with Plain payload (0x5B) triggers `FaultTornIfaceConfusion`!
			prog: formal.Program{
				Name:        "rs_torn_iface",
				AtomicTypes: map[int]formal.TypeDesc{1: routeIfaceTy},
				Main: []formal.Stmt{
					{Kind: formal.StmtAlloc, DstVar: "rt", AllocType: routeIfaceTy, InitVal: formal.TwoWordValue{Word0: 0x5B, Word1: 0x5B}},
					{Kind: formal.StmtAtomicStore, AtomicCell: 1, SrcVar: "rt"},
					{
						Kind: formal.StmtSpawn,
						SpawnBody: []formal.Stmt{
							{Kind: formal.StmtAtomicLoad, AtomicCell: 1, DstVar: "rw"},
							{Kind: formal.StmtWriteField, SrcVar: "rw", WriteVal: formal.TwoWordValue{Word0: 0x6A, Word1: 0x6A}},
						},
					},
					{Kind: formal.StmtAtomicLoad, AtomicCell: 1, DstVar: "rr"},
					{Kind: formal.StmtReadField, SrcVar: "rr"},
				},
			},
			wantFault: formal.FaultTornIfaceConfusion,
		},
		{
			// 3. `rs_w_mapwrites`: atomic.Pointer[map[string]int] where publisher retains `m`
			//    and writes concurrently with worker loading `*sessions.Load()`.
			prog: formal.Program{
				Name:        "rs_w_mapwrites",
				AtomicTypes: map[int]formal.TypeDesc{1: sessionMapTy},
				Main: []formal.Stmt{
					{Kind: formal.StmtAlloc, DstVar: "m", AllocType: sessionMapTy, InitVal: formal.TwoWordValue{Word0: 0}},
					{Kind: formal.StmtAtomicStore, AtomicCell: 1, SrcVar: "m"},
					{
						Kind: formal.StmtSpawn,
						SpawnBody: []formal.Stmt{
							{Kind: formal.StmtAtomicLoad, AtomicCell: 1, DstVar: "mw"},
							{Kind: formal.StmtMapWrite, SrcVar: "mw", WriteVal: formal.TwoWordValue{Word0: 1}},
						},
					},
					{Kind: formal.StmtMapWrite, SrcVar: "m", WriteVal: formal.TwoWordValue{Word0: 2}},
				},
			},
			wantFault: formal.FaultConcurrentMapWrite,
		},
	}

	for _, tc := range witnesses {
		t.Run(tc.prog.Name, func(t *testing.T) {
			// 1. Uncontracted overrides accept the program without error...
			uncontractedErrs := formal.CheckProgram(tc.prog, formal.RegimeUncontractedOverrides)
			if len(uncontractedErrs) != 0 {
				t.Fatalf("expected uncontracted regime to accept %s, got: %s",
					tc.prog.Name, formal.FormatTypeErrors(uncontractedErrs))
			}

			// 2. ...yet exhaustive small-step exploration convicts a concrete memory fault!
			res := formal.ExploreSchedules(tc.prog, 25000)
			if res.CompletedSchedules == 0 {
				t.Fatalf("%s: vacuous schedule exploration (0 completed schedules)", tc.prog.Name)
			}
			if !hasFaultKind(res.Faults, tc.wantFault) {
				t.Fatalf("%s: expected fault %s, got faults=%+v", tc.prog.Name, tc.wantFault, res.Faults)
			}

			// 3. Contracted Function Hooks (`RegimeContractedHooks`) reject every witness statically!
			contractedErrs := formal.CheckProgram(tc.prog, formal.RegimeContractedHooks)
			if len(contractedErrs) == 0 {
				t.Fatalf("Contracted Function Hooks MUST reject %s at compile time, but accepted it!", tc.prog.Name)
			}
		})
	}
}

// TestContractedWellTypedConcurrentProgramsAreDataRaceFree exhaustively verifies
// Data-Race-Freedom (`Faults == 0` across 100% of interleaved schedules) for
// well-typed concurrent programs satisfying `RegimeContractedHooks`.
func TestContractedWellTypedConcurrentProgramsAreDataRaceFree(t *testing.T) {
	immRouterTy := formal.TypeDesc{Name: "ImmRouter", SafeImm: true, FieldKind: formal.FieldScalar}
	isoBufTy := formal.TypeDesc{Name: "IsoBuffer", SafeImm: false, FieldKind: formal.FieldScalar}
	mutexCounterTy := formal.TypeDesc{Name: "MutexCounter", SafeImm: false, FieldKind: formal.FieldScalar}

	wellTypedPrograms := []formal.Program{
		{
			// 1. Copy-on-write publication of //gosree:imm Router via atomic.Pointer[ImmRouter]:
			//    writers publish freshly allocated immutable snapshots (`Store`), readers `Load()` `CapImm`.
			Name:        "cow_immutable_atomic_router",
			AtomicTypes: map[int]formal.TypeDesc{1: immRouterTy},
			Main: []formal.Stmt{
				{Kind: formal.StmtAlloc, DstVar: "snap1", AllocType: immRouterTy, InitVal: formal.TwoWordValue{Word0: 1, Word1: 1}},
				{Kind: formal.StmtAtomicStore, AtomicCell: 1, SrcVar: "snap1"},
				{
					Kind: formal.StmtSpawn,
					SpawnBody: []formal.Stmt{
						{Kind: formal.StmtAlloc, DstVar: "snap2", AllocType: immRouterTy, InitVal: formal.TwoWordValue{Word0: 4096, Word1: 4096}},
						{Kind: formal.StmtAtomicStore, AtomicCell: 1, SrcVar: "snap2"},
					},
				},
				{Kind: formal.StmtAtomicLoad, AtomicCell: 1, DstVar: "cur"},
				{Kind: formal.StmtReadField, SrcVar: "cur"},
			},
		},
		{
			// 2. Affine `CapIso` ownership transfer into a spawned goroutine:
			//    parent writes before `go`, transfers `Iso`, and never touches `buf` afterward!
			Name: "affine_iso_move_across_spawn",
			Main: []formal.Stmt{
				{Kind: formal.StmtAlloc, DstVar: "buf", AllocType: isoBufTy, InitVal: formal.TwoWordValue{Word0: 10}},
				{Kind: formal.StmtWriteField, SrcVar: "buf", WriteVal: formal.TwoWordValue{Word0: 20}},
				{
					Kind:      formal.StmtSpawn,
					SpawnArgs: map[string]string{"ownedBuf": "buf"},
					SpawnBody: []formal.Stmt{
						{Kind: formal.StmtWriteField, SrcVar: "ownedBuf", WriteVal: formal.TwoWordValue{Word0: 42}},
						{Kind: formal.StmtReadField, SrcVar: "ownedBuf"},
					},
				},
				{Kind: formal.StmtAlloc, DstVar: "parentFresh", AllocType: isoBufTy, InitVal: formal.TwoWordValue{Word0: 7}},
				{Kind: formal.StmtWriteField, SrcVar: "parentFresh", WriteVal: formal.TwoWordValue{Word0: 8}},
			},
		},
		{
			// 3. `sync.Mutex`-guarded concurrent read/write across parent & child goroutine.
			Name:         "mutex_guarded_shared_mutation",
			InitialLocks: 1,
			Main: []formal.Stmt{
				{Kind: formal.StmtAlloc, DstVar: "ctr", AllocType: mutexCounterTy, MutexID: 1, InitVal: formal.TwoWordValue{Word0: 0}},
				{
					Kind:      formal.StmtSpawn,
					SpawnArgs: map[string]string{"cCtr": "ctr"},
					SpawnBody: []formal.Stmt{
						{Kind: formal.StmtLock, MutexID: 1},
						{Kind: formal.StmtWriteField, SrcVar: "cCtr", WriteVal: formal.TwoWordValue{Word0: 1}},
						{Kind: formal.StmtUnlock, MutexID: 1},
					},
				},
				{Kind: formal.StmtLock, MutexID: 1},
				{Kind: formal.StmtWriteField, SrcVar: "ctr", WriteVal: formal.TwoWordValue{Word0: 2}},
				{Kind: formal.StmtReadField, SrcVar: "ctr"},
				{Kind: formal.StmtUnlock, MutexID: 1},
			},
		},
	}

	for _, prog := range wellTypedPrograms {
		t.Run(prog.Name, func(t *testing.T) {
			errs := formal.CheckProgram(prog, formal.RegimeContractedHooks)
			if len(errs) != 0 {
				t.Fatalf("%s rejected by CheckProgram: %s", prog.Name, formal.FormatTypeErrors(errs))
			}
			res := formal.ExploreSchedules(prog, 50000)
			if res.CompletedSchedules < 2 {
				t.Fatalf("%s: expected multiple concurrent schedules explored, got %+v", prog.Name, res)
			}
			if len(res.Faults) != 0 {
				t.Fatalf("%s: well-typed contracted program exhibited safety fault: %+v", prog.Name, res.Faults)
			}
		})
	}

	// Verify Lean 4 specification modules exist, define the active mechanized theorems,
	// and isolate unimplemented future-work hooks outside FeatherweightGoSree.lean.
	specsDir := filepath.Join("..", "..", "specs")
	rootSrc, err := os.ReadFile(filepath.Join(specsDir, "FeatherweightGoSree.lean"))
	if err != nil {
		t.Fatalf("missing root Lean 4 spec: %v", err)
	}
	if strings.Contains(string(rootSrc), "import FGS.FutureWork") {
		t.Fatalf("FeatherweightGoSree.lean must not import unimplemented FutureWork hooks")
	}

	syntaxSrc, err := os.ReadFile(filepath.Join(specsDir, "FGS", "Syntax.lean"))
	if err != nil {
		t.Fatalf("missing FGS/Syntax.lean: %v", err)
	}
	for _, required := range []string{
		"def activeContracts",
		"def HookContainerPublishOK",
		"def HookContainerLoadCap",
		"def HookPoolGetCap",
		"def conformanceCases",
	} {
		if !strings.Contains(string(syntaxSrc), required) {
			t.Fatalf("FGS/Syntax.lean missing %q", required)
		}
	}
	for _, forbidden := range []string{"HookBoxErrorOK", "HookCancelFuncCapturesOK"} {
		if strings.Contains(string(syntaxSrc), forbidden) {
			t.Fatalf("FGS/Syntax.lean must not contain unimplemented hook %q", forbidden)
		}
	}

	soundnessSrc, err := os.ReadFile(filepath.Join(specsDir, "FGS", "Soundness.lean"))
	if err != nil {
		t.Fatalf("missing FGS/Soundness.lean: %v", err)
	}
	for _, required := range []string{
		"theorem progress",
		"theorem preservation",
		"theorem preservation_star",
		"theorem data_race_freedom",
		"theorem header_safety",
		"theorem soundness_drf",
	} {
		if !strings.Contains(string(soundnessSrc), required) {
			t.Fatalf("FGS/Soundness.lean missing %q", required)
		}
	}
}

// TestExportedLeanContractsAndConformanceFixtures verifies the generated Go artifacts
// in internal/formal/contracts_generated.go cover all 5 active stdlib container families
// and provide non-empty, well-formed conformance fixtures.
func TestExportedLeanContractsAndConformanceFixtures(t *testing.T) {
	if len(formal.ExportedContainerContracts) != 17 {
		t.Fatalf("expected 17 exported container contracts, got %d", len(formal.ExportedContainerContracts))
	}
	seenFamilies := map[string]int{}
	for _, c := range formal.ExportedContainerContracts {
		seenFamilies[c.Family]++
	}
	for _, fam := range []string{"atomic.Pointer", "atomic.Value", "sync.Map", "sync.Pool", "context.WithValue"} {
		if seenFamilies[fam] == 0 {
			t.Fatalf("missing exported contracts for container family %q", fam)
		}
	}
	if len(formal.ExportedConformanceCases) < 20 {
		t.Fatalf("expected at least 20 exported conformance cases, got %d", len(formal.ExportedConformanceCases))
	}
	seenIDs := map[string]bool{}
	for _, tc := range formal.ExportedConformanceCases {
		if seenIDs[tc.ID] {
			t.Fatalf("duplicate conformance case ID %q", tc.ID)
		}
		seenIDs[tc.ID] = true
		if tc.ExpectClean && tc.ExpectedCode != "" {
			t.Fatalf("case %q expects clean but has ExpectedCode=%q", tc.ID, tc.ExpectedCode)
		}
		if !tc.ExpectClean && tc.ExpectedCode == "" {
			t.Fatalf("case %q expects diagnostic but has empty ExpectedCode", tc.ID)
		}
	}
}
