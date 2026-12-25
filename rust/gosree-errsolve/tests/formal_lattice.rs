//! Formal semilattice, fixpoint quiescence, termination, and `GSE1`/`GSR1` frame
//! verification for `gosree-errsolve`.

#![allow(clippy::disallowed_methods)]

use gosree_errsolve::{
    decode_package, encode_result, solve_frame, solve_package, BlockIR, Finding, FuncIR, OpIR,
    PackageResult, PhiIR, SolveError, Terminator, TupleMeta, ASSIGN_NIL_MUST_NIL,
    ASSIGN_NIL_NON_NIL, COND_IS_NIL, COND_OPAQUE, FUNC_RETURNS_CONCRETE_ERR_PTR, NONE_U32,
    REQ_MAGIC, RESP_MAGIC, RULE_ERR002, RULE_ERR004, SLOT_IS_ERROR, SUB_ERR002_UNCHECKED,
    SUB_ERR004_MAY_NIL, SUB_ERR004_MUST_NIL,
};

/// Proves fixpoint soundness across asymmetric diamond Phi merges (`bb0 -> {bb2, bb1}`,
/// `bb1 -> bb2 -> bb3`) where `bb2` is popped before `bb1`, and `bb1`'s outgoing state
/// matches `in_states[2]` (already seeded by `bb0`) while newly activating `bb2`'s second
/// `PhiIR` arm (`s1 = MustNil` / `Origin::Single(0)`).
///
/// Pre-fix bug: gating worklist re-enqueue solely on `in_states[succ].join_from(edge_st)`
/// skipped re-running `bb2` when `out_edges[1]` transitioned from `unreachable` to
/// `reachable` with the same ambient slot values as `in_states[2]`, leaving `bb3` with
/// a stale `NonNil` / `Safe` state and causing false negatives in Phase 1
/// (`may_return_nil == false`), `ERR004`, and `ERR002`.
#[test]
fn diamond_phi_late_predecessor_propagates_to_downstream_err004_and_err002() {
    // 1. Concrete error pointer diamond (`ERR004` + `may_return_nil`):
    //    slot 0: NonNil, slot 1: MustNil, slot 2: Phi(bb0: s0, bb1: s1) -> MayNil.
    let err004_fn = FuncIR {
        flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
        slot_flags: vec![0, 0, 0],
        tuples: vec![],
        blocks: vec![
            // bb0: s0 = NonNil; s1 = MustNil; branch true->bb2 (popped first!), false->bb1
            BlockIR {
                phis: vec![],
                ops: vec![
                    OpIR::AssignSlot {
                        site_id: 1,
                        dst_slot: 0,
                        src_slot: NONE_U32,
                        nil_hint: ASSIGN_NIL_NON_NIL,
                        writable_hint: 0,
                    },
                    OpIR::AssignSlot {
                        site_id: 2,
                        dst_slot: 1,
                        src_slot: NONE_U32,
                        nil_hint: ASSIGN_NIL_MUST_NIL,
                        writable_hint: 0,
                    },
                ],
                term: Terminator::Cond {
                    true_bb: 2,
                    false_bb: 1,
                    cond_kind: COND_OPAQUE,
                    cond_slot: NONE_U32,
                },
            },
            // bb1: pass-through Jump -> bb2 (carries identical ambient slots to bb0!)
            BlockIR {
                phis: vec![],
                ops: vec![],
                term: Terminator::Jump { target: 2 },
            },
            // bb2: s2 = phi(bb0: s0 [NonNil], bb1: s1 [MustNil]) -> Jump bb3
            BlockIR {
                phis: vec![PhiIR {
                    dst_slot: 2,
                    incoming: vec![(0, 0), (1, 1)],
                }],
                ops: vec![],
                term: Terminator::Jump { target: 3 },
            },
            // bb3: boxes s2 into `error` interface and returns s2 as concrete `*MyErr`
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::BoxConcreteErr {
                    site_id: 40,
                    ptr_slot: 2,
                }],
                term: Terminator::Return {
                    site_id: 41,
                    ret_slot: 2,
                    flags: 0,
                },
            },
        ],
    };

    let res = solve_package(&[err004_fn], &mut || true)
        .unwrap_or_else(|e| panic!("solve err004 diamond: {e:?}"));
    assert_eq!(
        res.may_return_nil,
        vec![true],
        "Phase 1 must prove concrete-nil reachability across late Phi predecessor"
    );
    assert!(
        res.findings.contains(&Finding {
            func_idx: 0,
            site_id: 40,
            rule_code: RULE_ERR004,
            sub_kind: SUB_ERR004_MAY_NIL,
        }),
        "Phase 2 must report ERR004 downstream of diamond Phi, got {:?}",
        res.findings
    );

    // 2. Unchecked companion value diamond (`ERR002`):
    //    slot 0: Safe companion, slot 1: Unchecked Single(0) companion, slot 2: err, slot 3: Phi(bb0: s0, bb1: s1)
    let err002_fn = FuncIR {
        flags: 0,
        slot_flags: vec![0, 0, SLOT_IS_ERROR, 0],
        tuples: vec![TupleMeta {
            err_slot: 2,
            call_site_id: 10,
            flags: 0,
        }],
        blocks: vec![
            BlockIR {
                phis: vec![],
                ops: vec![
                    OpIR::BindTuple {
                        site_id: 10,
                        tuple_id: 0,
                        err_slot: 2,
                        companions: vec![1],
                    },
                    OpIR::ObserveErr {
                        site_id: 11,
                        slot: 2,
                    },
                ],
                term: Terminator::Cond {
                    true_bb: 2,
                    false_bb: 1,
                    cond_kind: COND_OPAQUE,
                    cond_slot: NONE_U32,
                },
            },
            BlockIR {
                phis: vec![],
                ops: vec![],
                term: Terminator::Jump { target: 2 },
            },
            BlockIR {
                phis: vec![PhiIR {
                    dst_slot: 3,
                    incoming: vec![(0, 0), (1, 1)],
                }],
                ops: vec![],
                term: Terminator::Jump { target: 3 },
            },
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::UseCompanion {
                    site_id: 77,
                    slot: 3,
                }],
                term: Terminator::Stop,
            },
        ],
    };

    let res2 = solve_package(&[err002_fn], &mut || true)
        .unwrap_or_else(|e| panic!("solve err002 diamond: {e:?}"));
    assert!(
        res2.findings.contains(&Finding {
            func_idx: 0,
            site_id: 77,
            rule_code: RULE_ERR002,
            sub_kind: SUB_ERR002_UNCHECKED,
        }),
        "Phase 2 must report ERR002 downstream of diamond Phi, got {:?}",
        res2.findings
    );
}

/// Proves cyclic loop convergence when an `err == nil` promotion (`COND_IS_NIL`) on
/// iteration 1 is invalidated on iteration 2 by a back-edge reassigning `err` to an
/// unrelated error (`ErrLink::Tuple(0) -> ErrLink::None`), ensuring `out_edges` never
/// oscillates and converges well inside the iteration budget.
#[test]
fn cyclic_err_link_invalidation_converges_monotonically_without_oscillation() {
    // bb0: BindTuple(tuple 0 -> err s0, comp s1); Jump bb1
    // bb1: Cond(COND_IS_NIL s0) -> true: bb2, false: bb3
    // bb2: s2 = Phi(bb1: s1); AssignSlot(s0 = NonNil [clears ErrLink to None!]); Cond -> true: bb1 (back-edge!), false: bb4
    // bb3: Stop
    // bb4: UseCompanion(s2); Stop
    let loop_fn = FuncIR {
        flags: 0,
        slot_flags: vec![SLOT_IS_ERROR, 0, 0],
        tuples: vec![TupleMeta {
            err_slot: 0,
            call_site_id: 1,
            flags: 0,
        }],
        blocks: vec![
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::BindTuple {
                    site_id: 1,
                    tuple_id: 0,
                    err_slot: 0,
                    companions: vec![1],
                }],
                term: Terminator::Jump { target: 1 },
            },
            BlockIR {
                phis: vec![],
                ops: vec![],
                term: Terminator::Cond {
                    true_bb: 2,
                    false_bb: 3,
                    cond_kind: COND_IS_NIL,
                    cond_slot: 0,
                },
            },
            BlockIR {
                phis: vec![PhiIR {
                    dst_slot: 2,
                    incoming: vec![(1, 1)],
                }],
                ops: vec![OpIR::AssignSlot {
                    site_id: 2,
                    dst_slot: 0,
                    src_slot: NONE_U32,
                    nil_hint: ASSIGN_NIL_MUST_NIL, // err = nil (unlinked from tuple 0!)
                    writable_hint: 0,
                }],
                term: Terminator::Cond {
                    true_bb: 1,
                    false_bb: 4,
                    cond_kind: COND_OPAQUE,
                    cond_slot: NONE_U32,
                },
            },
            BlockIR {
                phis: vec![],
                ops: vec![],
                term: Terminator::Stop,
            },
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::UseCompanion {
                    site_id: 99,
                    slot: 2,
                }],
                term: Terminator::Stop,
            },
        ],
    };

    let res = solve_package(&[loop_fn], &mut || true)
        .unwrap_or_else(|e| panic!("loop must converge: {e:?}"));
    // On iteration 1, `s0` is `ErrLink::Tuple(0)`, so `s0 == nil` promotes `s1` to `Safe`.
    // On iteration 2 via back-edge `bb2 -> bb1`, `s0` was reassigned (`ErrLink::None`),
    // so `s0 == nil` no longer proves `s1` (from an unchecked path if any) was checked —
    // monotone `out_edges` join (`Safe ⊔ Single(0) = Single(0)`) converges in 2 passes!
    assert!(
        res.findings.contains(&Finding {
            func_idx: 0,
            site_id: 99,
            rule_code: RULE_ERR002,
            sub_kind: SUB_ERR002_UNCHECKED,
        }),
        "back-edge unlinked err = nil must conservatively flag ERR002 rather than oscillating or trusting unlinked nil: {:?}",
        res.findings
    );
}

/// Verifies `GSE1` / `GSR1` binary frame boundary invariants: trailing-byte rejection,
/// truncated-header rejection, magic-byte enforcement, and deterministic `GSR1` encoding.
#[test]
fn gse1_gsr1_binary_protocol_enforces_exact_framing_and_determinism() {
    let mut valid_empty = Vec::new();
    valid_empty.extend_from_slice(&REQ_MAGIC);
    valid_empty.extend_from_slice(&0u32.to_le_bytes());
    let funcs = decode_package(&valid_empty).unwrap_or_else(|e| panic!("valid empty GSE1: {e:?}"));
    assert!(funcs.is_empty());

    let out =
        solve_frame(&valid_empty, || true).unwrap_or_else(|e| panic!("solve empty GSE1: {e:?}"));
    assert_eq!(&out[0..4], &RESP_MAGIC);
    assert_eq!(out.len(), 12); // magic(4) + num_funcs(4) + num_findings(4)

    // Disproof 1: Trailing byte MUST fail closed with `TrailingBytes(1)`.
    let mut with_trailing = valid_empty.clone();
    with_trailing.push(0x00);
    assert_eq!(
        decode_package(&with_trailing).unwrap_err(),
        SolveError::TrailingBytes(1)
    );

    // Disproof 2: Truncated header MUST fail closed with `Truncated`.
    assert_eq!(
        decode_package(&valid_empty[..7]).unwrap_err(),
        SolveError::Truncated
    );

    // Disproof 3: Corrupted magic MUST fail closed with `BadMagic`.
    let mut bad_magic = valid_empty;
    bad_magic[3] = b'2';
    assert_eq!(
        decode_package(&bad_magic).unwrap_err(),
        SolveError::BadMagic
    );

    // Deterministic `GSR1` encoding check
    let pkg_res = PackageResult {
        may_return_nil: vec![true, false],
        findings: vec![Finding {
            func_idx: 0,
            site_id: 42,
            rule_code: RULE_ERR004,
            sub_kind: SUB_ERR004_MAY_NIL,
        }],
    };
    let enc1 = encode_result(&pkg_res);
    let enc2 = encode_result(&pkg_res);
    assert_eq!(enc1, enc2);
    assert_eq!(&enc1[0..4], &RESP_MAGIC);
}

struct XorShift64(u64);

impl XorShift64 {
    fn next(&mut self) -> u64 {
        let mut x = self.0;
        x ^= x << 13;
        x ^= x >> 7;
        x ^= x << 17;
        self.0 = x;
        x
    }

    fn range(&mut self, upper: usize) -> usize {
        (self.next() as usize) % upper
    }
}

fn gen_random_cyclic_cfg(rng: &mut XorShift64) -> FuncIR {
    use gosree_errsolve::{
        ASSIGN_NIL_COPY, ASSIGN_NIL_MAY_NIL, COND_GT_ZERO, COND_NOT_NIL, FUNC_RETURNS_ERROR,
        RET_CONCRETE_LITERAL_NIL, RET_LITERAL_NIL_ERR, SLOT_INIT_WRITABLE, TUPLE_ERR_BLANKED,
        TUPLE_IO_READ,
    };

    let n_slots = 3 + rng.range(4); // 3..=6 slots
    let n_tuples = 2 + rng.range(3); // 2..=4 tuples
    let n_blocks = 4 + rng.range(6); // 4..=9 blocks

    let mut slot_flags = vec![0u8; n_slots];
    slot_flags[0] = SLOT_IS_ERROR;
    if n_slots > 1 && rng.range(2) == 0 {
        slot_flags[1] = SLOT_IS_ERROR;
    }
    if n_slots > 2 && rng.range(2) == 0 {
        slot_flags[2] = SLOT_INIT_WRITABLE;
    }

    let mut tuples = Vec::with_capacity(n_tuples);
    for t in 0..n_tuples {
        let flags = match rng.range(4) {
            0 => TUPLE_ERR_BLANKED,
            1 => TUPLE_IO_READ,
            _ => 0,
        };
        tuples.push(TupleMeta {
            err_slot: (t % 2) as u32,
            call_site_id: 100 + t as u32,
            flags,
        });
    }

    // Pre-pick terminators so we can build valid incoming predecessor lists for Phis.
    let mut terms = Vec::with_capacity(n_blocks);
    let mut preds: Vec<Vec<u32>> = vec![Vec::new(); n_blocks];
    for bb in 0..n_blocks {
        let term = if bb + 1 == n_blocks {
            match rng.range(3) {
                0 => Terminator::Stop,
                1 => Terminator::Return {
                    site_id: 900 + bb as u32,
                    ret_slot: rng.range(n_slots) as u32,
                    flags: if rng.range(2) == 0 {
                        RET_LITERAL_NIL_ERR
                    } else {
                        0
                    },
                },
                _ => Terminator::Return {
                    site_id: 900 + bb as u32,
                    ret_slot: NONE_U32,
                    flags: RET_CONCRETE_LITERAL_NIL,
                },
            }
        } else if rng.range(4) == 0 {
            let target = rng.range(n_blocks) as u32;
            preds[target as usize].push(bb as u32);
            Terminator::Jump { target }
        } else {
            let true_bb = rng.range(n_blocks) as u32;
            let false_bb = rng.range(n_blocks) as u32;
            preds[true_bb as usize].push(bb as u32);
            if false_bb != true_bb {
                preds[false_bb as usize].push(bb as u32);
            }
            let cond_kind = match rng.range(4) {
                0 => COND_IS_NIL,
                1 => COND_NOT_NIL,
                2 => COND_GT_ZERO,
                _ => COND_OPAQUE,
            };
            let cond_slot = if cond_kind == COND_OPAQUE {
                NONE_U32
            } else {
                rng.range(n_slots) as u32
            };
            Terminator::Cond {
                true_bb,
                false_bb,
                cond_kind,
                cond_slot,
            }
        };
        terms.push(term);
    }

    let mut blocks = Vec::with_capacity(n_blocks);
    let mut site_id = 1u32;
    for (bb, term) in terms.into_iter().enumerate() {
        let mut phis = Vec::new();
        if bb == 0 && rng.range(3) == 0 {
            // Generate entry-block Phis (empty or referencing arbitrary predecessors/back-edges)
            // so randomized invariance tests exercise pure-join Phi semantics at bb0.
            let dst_slot = rng.range(n_slots) as u32;
            let mut incoming = Vec::new();
            for &p in &preds[0] {
                if rng.range(2) == 0 {
                    incoming.push((p, rng.range(n_slots) as u32));
                }
            }
            if incoming.is_empty() && rng.range(2) == 0 {
                incoming.push((rng.range(n_blocks) as u32, rng.range(n_slots) as u32));
            }
            phis.push(PhiIR { dst_slot, incoming });
        } else if bb > 0 && !preds[bb].is_empty() && rng.range(2) == 0 {
            let dst_slot = rng.range(n_slots) as u32;
            let partial = rng.range(2) == 0;
            let incoming = if partial {
                // Omit at least one predecessor (including possibly all) to test partial Phis.
                preds[bb]
                    .iter()
                    .enumerate()
                    .filter_map(|(idx, &p)| {
                        if idx != 0 && rng.range(2) == 0 {
                            Some((p, rng.range(n_slots) as u32))
                        } else {
                            None
                        }
                    })
                    .collect()
            } else {
                preds[bb]
                    .iter()
                    .map(|&p| (p, rng.range(n_slots) as u32))
                    .collect()
            };
            phis.push(PhiIR { dst_slot, incoming });
        }

        let n_ops = 1 + rng.range(4);
        let mut ops = Vec::with_capacity(n_ops);
        for _ in 0..n_ops {
            site_id += 1;
            let op = match rng.range(10) {
                0 => OpIR::BindTuple {
                    site_id,
                    tuple_id: rng.range(n_tuples) as u32,
                    err_slot: if rng.range(4) == 0 {
                        NONE_U32
                    } else {
                        rng.range(n_slots) as u32
                    },
                    companions: vec![rng.range(n_slots) as u32],
                },
                1 => OpIR::BindErr {
                    site_id,
                    err_slot: rng.range(n_slots) as u32,
                },
                2 => OpIR::AssignSlot {
                    site_id,
                    dst_slot: rng.range(n_slots) as u32,
                    src_slot: if rng.range(2) == 0 {
                        NONE_U32
                    } else {
                        rng.range(n_slots) as u32
                    },
                    nil_hint: match rng.range(4) {
                        0 => ASSIGN_NIL_COPY,
                        1 => ASSIGN_NIL_NON_NIL,
                        2 => ASSIGN_NIL_MUST_NIL,
                        _ => ASSIGN_NIL_MAY_NIL,
                    },
                    writable_hint: rng.range(2) as u8,
                },
                3 => OpIR::ObserveErr {
                    site_id,
                    slot: rng.range(n_slots) as u32,
                },
                4 => OpIR::UseCompanion {
                    site_id,
                    slot: rng.range(n_slots) as u32,
                },
                5 => OpIR::BoxConcreteErr {
                    site_id,
                    ptr_slot: rng.range(n_slots) as u32,
                },
                6 => OpIR::MarkWritable {
                    site_id,
                    res_slot: rng.range(n_slots) as u32,
                },
                7 => OpIR::UnhandledClose {
                    site_id,
                    res_slot: rng.range(n_slots) as u32,
                    is_defer: rng.range(2) == 0,
                },
                8 => OpIR::ShadowErr {
                    site_id,
                    inner_slot: rng.range(n_slots) as u32,
                    outer_slot: rng.range(n_slots) as u32,
                },
                _ => OpIR::UnhandledErr { site_id },
            };
            ops.push(op);
        }

        blocks.push(BlockIR { phis, ops, term });
    }

    FuncIR {
        flags: FUNC_RETURNS_ERROR | FUNC_RETURNS_CONCRETE_ERR_PTR,
        slot_flags,
        tuples,
        blocks,
    }
}

/// Proves that across 100 randomized cyclic CFGs (with tuple binds, nil/not-nil/gt-zero
/// branches, back-edges, and multi-predecessor Phis), FIFO, LIFO (reversed), and multiple
/// shuffled worklist schedules converge to bit-identical fixpoint states and `Finding` lists.
#[test]
fn randomized_cyclic_cfgs_are_worklist_order_invariant() {
    use gosree_errsolve::{solve_function_with_worklist_order, WorklistOrder};

    let mut rng = XorShift64(0x9E37_79B9_7F4A_7C15);
    let orders = [
        WorklistOrder::Fifo,
        WorklistOrder::Lifo,
        WorklistOrder::Shuffled(1),
        WorklistOrder::Shuffled(42),
        WorklistOrder::Shuffled(0xDEAD_BEEF),
    ];

    for case_idx in 0..100 {
        let fn_ir = gen_random_cyclic_cfg(&mut rng);
        let baseline = solve_function_with_worklist_order(0, &fn_ir, &[], WorklistOrder::Fifo)
            .unwrap_or_else(|e| panic!("case {case_idx} FIFO failed: {e}"));

        for &order in &orders[1..] {
            let got = solve_function_with_worklist_order(0, &fn_ir, &[], order)
                .unwrap_or_else(|e| panic!("case {case_idx} {order:?} failed: {e}"));
            assert_eq!(
                baseline, got,
                "case {case_idx}: converged state or findings diverged between Fifo and {order:?}"
            );
        }
    }
}

/// Regression test for the 4-block partial-Phi non-monotonicity reproducer:
/// - bb0: s0 = MustNil; Cond(OPAQUE) -> true: bb1, false: bb2
/// - bb1: Jump bb2
/// - bb2: s1 = Phi(bb1: s0) [omits predecessor bb0!]; Jump bb3
/// - bb3: BoxConcreteErr(s1); Stop
///
/// Pre-fix bug: under LIFO, bb2 popped before bb1 while `out_edges[1]` was unreachable,
/// leaving `s1 = MayNil` from `base` and tainting `bb3` permanently (`ERR004_MAY_NIL`),
/// whereas FIFO popped bb1 first and produced `ERR004_MUST_NIL`.
#[test]
fn four_block_partial_phi_reproducer_is_worklist_order_invariant() {
    use gosree_errsolve::{solve_function_with_worklist_order, WorklistOrder};

    let fn_ir = FuncIR {
        flags: 0,
        slot_flags: vec![0, 0],
        tuples: vec![],
        blocks: vec![
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::AssignSlot {
                    site_id: 1,
                    dst_slot: 0,
                    src_slot: NONE_U32,
                    nil_hint: ASSIGN_NIL_MUST_NIL,
                    writable_hint: 0,
                }],
                term: Terminator::Cond {
                    true_bb: 1,
                    false_bb: 2,
                    cond_kind: COND_OPAQUE,
                    cond_slot: NONE_U32,
                },
            },
            BlockIR {
                phis: vec![],
                ops: vec![],
                term: Terminator::Jump { target: 2 },
            },
            BlockIR {
                phis: vec![PhiIR {
                    dst_slot: 1,
                    incoming: vec![(1, 0)],
                }],
                ops: vec![],
                term: Terminator::Jump { target: 3 },
            },
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::BoxConcreteErr {
                    site_id: 2,
                    ptr_slot: 1,
                }],
                term: Terminator::Stop,
            },
        ],
    };

    let orders = [
        WorklistOrder::Fifo,
        WorklistOrder::Lifo,
        WorklistOrder::Shuffled(1),
        WorklistOrder::Shuffled(42),
        WorklistOrder::Shuffled(0xDEAD_BEEF),
    ];

    let baseline = solve_function_with_worklist_order(0, &fn_ir, &[], WorklistOrder::Fifo)
        .unwrap_or_else(|e| panic!("FIFO solve of 4-block partial-Phi reproducer failed: {e}"));
    assert_eq!(
        baseline.findings,
        vec![Finding {
            func_idx: 0,
            site_id: 2,
            rule_code: RULE_ERR004,
            sub_kind: SUB_ERR004_MUST_NIL,
        }],
        "4-block partial-Phi reproducer must emit ERR004_MUST_NIL"
    );

    for &order in &orders[1..] {
        let got = solve_function_with_worklist_order(0, &fn_ir, &[], order)
            .unwrap_or_else(|e| panic!("{order:?} solve failed: {e}"));
        assert_eq!(
            baseline, got,
            "4-block partial-Phi reproducer diverged between Fifo and {order:?}"
        );
    }
}

/// Regression test verifying entry-block `PhiIR` nodes with a back-edge converge identically
/// across FIFO, LIFO, and shuffled worklist orders under pure-join Phi semantics.
#[test]
fn entry_block_phi_with_backedge_is_worklist_order_invariant() {
    use gosree_errsolve::{solve_function_with_worklist_order, WorklistOrder};

    // bb0: s1 = Phi(bb1: s0); s0 = MustNil; Cond(OPAQUE) -> true: bb1, false: bb2
    // bb1: Jump bb0 (back-edge!)
    // bb2: BoxConcreteErr(s1); Stop
    let fn_ir = FuncIR {
        flags: 0,
        slot_flags: vec![0, 0],
        tuples: vec![],
        blocks: vec![
            BlockIR {
                phis: vec![PhiIR {
                    dst_slot: 1,
                    incoming: vec![(1, 0)],
                }],
                ops: vec![OpIR::AssignSlot {
                    site_id: 1,
                    dst_slot: 0,
                    src_slot: NONE_U32,
                    nil_hint: ASSIGN_NIL_MUST_NIL,
                    writable_hint: 0,
                }],
                term: Terminator::Cond {
                    true_bb: 1,
                    false_bb: 2,
                    cond_kind: COND_OPAQUE,
                    cond_slot: NONE_U32,
                },
            },
            BlockIR {
                phis: vec![],
                ops: vec![],
                term: Terminator::Jump { target: 0 },
            },
            BlockIR {
                phis: vec![],
                ops: vec![OpIR::BoxConcreteErr {
                    site_id: 2,
                    ptr_slot: 1,
                }],
                term: Terminator::Stop,
            },
        ],
    };

    let baseline = solve_function_with_worklist_order(0, &fn_ir, &[], WorklistOrder::Fifo)
        .unwrap_or_else(|e| panic!("FIFO solve of entry-block Phi failed: {e}"));
    assert_eq!(
        baseline.findings,
        vec![Finding {
            func_idx: 0,
            site_id: 2,
            rule_code: RULE_ERR004,
            sub_kind: SUB_ERR004_MUST_NIL,
        }]
    );

    for order in [
        WorklistOrder::Lifo,
        WorklistOrder::Shuffled(7),
        WorklistOrder::Shuffled(99),
    ] {
        let got = solve_function_with_worklist_order(0, &fn_ir, &[], order)
            .unwrap_or_else(|e| panic!("{order:?} solve failed: {e}"));
        assert_eq!(baseline, got);
    }
}

#[cfg(kani)]
mod kani_formal_lattice {
    use gosree_errsolve::{
        kani_support, BlockIR, FuncIR, OpIR, PhiIR, Terminator, TupleMeta, ASSIGN_NIL_MUST_NIL,
        COND_GT_ZERO, COND_IS_NIL, COND_NOT_NIL, NONE_U32, SLOT_IS_ERROR, TUPLE_IO_READ,
    };

    /// Proves that the composed production block transfer (`apply_phis_into` -> `step_op` ->
    /// `write_outgoing_edges`) on a `PhiIR` + `AssignSlot` + `COND_IS_NIL` block (mirroring the
    /// cyclic `err_link` invalidation CFG) is monotone over all symbolically ordered input
    /// states and predecessor edge states.
    #[kani::proof]
    #[kani::unwind(3)]
    fn prove_cyclic_err_link_invalidation_block_transfer_monotone() {
        let fn_ir = FuncIR {
            flags: 0,
            slot_flags: vec![SLOT_IS_ERROR, 0],
            tuples: vec![TupleMeta {
                err_slot: 0,
                call_site_id: 1,
                flags: 0,
            }],
            blocks: Vec::new(),
        };
        let block = BlockIR {
            phis: vec![PhiIR {
                dst_slot: 1,
                incoming: vec![(0, 1)],
            }],
            ops: vec![OpIR::AssignSlot {
                site_id: 2,
                dst_slot: 0,
                src_slot: NONE_U32,
                nil_hint: ASSIGN_NIL_MUST_NIL,
                writable_hint: 0,
            }],
            term: Terminator::Cond {
                true_bb: 2,
                false_bb: 3,
                cond_kind: COND_IS_NIL,
                cond_slot: 0,
            },
        };
        kani_support::assert_block_transfer_monotone(&fn_ir, &block, 1, 1, &[]);
    }

    /// Proves that the composed production block transfer (`apply_phis_into` -> `step_op` ->
    /// `write_outgoing_edges`) on a `PhiIR` + `BindTuple` + (`COND_NOT_NIL` | `COND_GT_ZERO`)
    /// block is monotone over all symbolically ordered input states and predecessor edge states.
    #[kani::proof]
    #[kani::unwind(3)]
    fn prove_cyclic_not_nil_and_gt_zero_block_transfer_monotone() {
        let use_gt_zero: bool = kani::any();
        let fn_ir = FuncIR {
            flags: 0,
            slot_flags: vec![SLOT_IS_ERROR, 0],
            tuples: vec![TupleMeta {
                err_slot: 0,
                call_site_id: 1,
                flags: if use_gt_zero { TUPLE_IO_READ } else { 0 },
            }],
            blocks: Vec::new(),
        };
        let block = BlockIR {
            phis: vec![PhiIR {
                dst_slot: 1,
                incoming: vec![(0, 1)],
            }],
            ops: vec![OpIR::BindTuple {
                site_id: 1,
                tuple_id: 0,
                err_slot: 0,
                companions: vec![1],
            }],
            term: Terminator::Cond {
                true_bb: 2,
                false_bb: 3,
                cond_kind: if use_gt_zero {
                    COND_GT_ZERO
                } else {
                    COND_NOT_NIL
                },
                cond_slot: if use_gt_zero { 1 } else { 0 },
            },
        };
        kani_support::assert_block_transfer_monotone(&fn_ir, &block, 1, 1, &[]);
    }

    /// Proves that the partial-Phi block from the 4-block reproducer (`s1 = Phi(pred0: s0);
    /// Jump bb3`) has a monotone production transfer (`apply_phis_into` -> `write_outgoing_edges`)
    /// even when `base` is already reachable (`MayNil`) while the listed predecessor transitions
    /// from unreachable to reachable (`MustNil`) — directly rejecting the pre-fix downward
    /// overwrite bug.
    #[kani::proof]
    #[kani::unwind(3)]
    fn prove_partial_phi_block_transfer_monotone() {
        let fn_ir = FuncIR {
            flags: 0,
            slot_flags: vec![0, 0],
            tuples: Vec::new(),
            blocks: Vec::new(),
        };
        let block = BlockIR {
            phis: vec![PhiIR {
                dst_slot: 1,
                incoming: vec![(0, 0)],
            }],
            ops: Vec::new(),
            term: Terminator::Jump { target: 3 },
        };
        kani_support::assert_block_transfer_monotone(&fn_ir, &block, 2, 2, &[]);
    }
}
