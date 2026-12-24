#![no_main]

use arbitrary::{Arbitrary, Unstructured};
use gosree_errsolve::{
    decode_package, encode_package, encode_result, solve_frame, solve_package, BlockIR, FuncIR,
    OpIR, PhiIR, SolveError, Terminator, TupleMeta, COND_OPAQUE, FUNC_EXTERNAL_MAY_NIL,
    FUNC_RETURNS_CONCRETE_ERR_PTR, FUNC_RETURNS_ERROR, MAX_BLOCKS, MAX_FUNCS, MAX_SLOTS,
    MAX_STATE_CELLS_PER_FUNC, NONE_U32, RET_CONCRETE_LITERAL_NIL, RET_LITERAL_NIL_ERR,
    SLOT_INIT_MAY_NIL_PARAM, SLOT_INIT_WRITABLE, SLOT_IS_ERROR, TUPLE_ERR_BLANKED, TUPLE_IO_READ,
};
use libfuzzer_sys::fuzz_target;

/// Tight per-input ceilings well inside the solver's hard limits so ASan runs fast without
/// sanitizer OOM noise while still exercising deep CFGs, SSA phis, and call-graph SCCs.
const FUZZ_MAX_FUNCS: usize = 32;
const FUZZ_MAX_BLOCKS: usize = 16;
const FUZZ_MAX_SLOTS: usize = 16;
const FUZZ_MAX_TUPLES: usize = 6;
const FUZZ_MAX_PHIS: usize = 3;
const FUZZ_MAX_PHI_ARITY: usize = 4;
const FUZZ_MAX_OPS: usize = 10;
const FUZZ_MAX_COMPANIONS: usize = 4;

#[derive(Debug)]
struct StructuredPackage {
    funcs: Vec<FuncIR>,
    /// Optional bounded countdown of `check_cancel` polls returning `true` before returning `false`,
    /// used to exercise mid-solve cancellation paths alongside the full uncancelled solve.
    cancel_budget: Option<u16>,
}

impl<'a> Arbitrary<'a> for StructuredPackage {
    fn arbitrary(u: &mut Unstructured<'a>) -> arbitrary::Result<Self> {
        let max_funcs = FUZZ_MAX_FUNCS.min(MAX_FUNCS);
        let max_blocks = FUZZ_MAX_BLOCKS.min(MAX_BLOCKS);
        let max_slots = FUZZ_MAX_SLOTS.min(MAX_SLOTS);

        let n_funcs = u.int_in_range(1..=max_funcs)?;
        let scc_mode: u8 = u.int_in_range(0..=3)?;
        let cancel_budget = if u.ratio(1, 4)? {
            Some(u.int_in_range(0..=64)?)
        } else {
            None
        };
        let mut funcs = Vec::with_capacity(n_funcs);

        for fi in 0..n_funcs {
            let flags = u.arbitrary::<u8>()?
                & (FUNC_RETURNS_ERROR | FUNC_RETURNS_CONCRETE_ERR_PTR | FUNC_EXTERNAL_MAY_NIL);
            let n_slots = u.int_in_range(1..=max_slots)?;
            let mut slot_flags = Vec::with_capacity(n_slots);
            for _ in 0..n_slots {
                slot_flags.push(
                    u.arbitrary::<u8>()?
                        & (SLOT_IS_ERROR | SLOT_INIT_MAY_NIL_PARAM | SLOT_INIT_WRITABLE),
                );
            }

            let n_tuples = u.int_in_range(1..=FUZZ_MAX_TUPLES)?;
            let mut tuples = Vec::with_capacity(n_tuples);
            for ti in 0..n_tuples {
                let tf = u.arbitrary::<u8>()? & (TUPLE_ERR_BLANKED | TUPLE_IO_READ);
                let err_slot = if tf & TUPLE_ERR_BLANKED != 0 {
                    NONE_U32
                } else {
                    u.int_in_range(0..=(n_slots as u32 - 1))?
                };
                tuples.push(TupleMeta {
                    err_slot,
                    call_site_id: (1000 * (fi as u32 + 1)) + ti as u32,
                    flags: tf,
                });
            }

            let max_blocks_for_slots =
                (MAX_STATE_CELLS_PER_FUNC / (n_slots as u64)).min(max_blocks as u64) as usize;
            let n_blocks = if max_blocks_for_slots == 0 {
                0
            } else {
                u.int_in_range(0..=max_blocks_for_slots)?
            };

            let mut blocks = Vec::with_capacity(n_blocks);
            let mut site_seq: u32 = 10_000 * (fi as u32 + 1);

            for bi in 0..n_blocks {
                let mut phis = Vec::new();
                if bi > 0 {
                    let n_phis = u.int_in_range(0..=FUZZ_MAX_PHIS)?;
                    for _ in 0..n_phis {
                        let arity = u.int_in_range(1..=FUZZ_MAX_PHI_ARITY)?;
                        let mut incoming = Vec::with_capacity(arity);
                        for k in 0..arity {
                            let pred = if k == 0 {
                                u.int_in_range(0..=(bi as u32 - 1))?
                            } else {
                                u.int_in_range(0..=(n_blocks as u32 - 1))?
                            };
                            let src = u.int_in_range(0..=(n_slots as u32 - 1))?;
                            incoming.push((pred, src));
                        }
                        phis.push(PhiIR {
                            dst_slot: u.int_in_range(0..=(n_slots as u32 - 1))?,
                            incoming,
                        });
                    }
                }

                let n_ops = u.int_in_range(0..=FUZZ_MAX_OPS)?;
                let mut ops = Vec::with_capacity(n_ops);
                for oi in 0..n_ops {
                    site_seq = site_seq.wrapping_add(1);
                    let slot_a = u.int_in_range(0..=(n_slots as u32 - 1))?;
                    let slot_b = u.int_in_range(0..=(n_slots as u32 - 1))?;
                    let op_choice: u8 = if bi == 0 && oi == 0 && scc_mode != 0 {
                        4 // Force structured SCC call edge
                    } else {
                        u.int_in_range(0..=10)?
                    };

                    let op = match op_choice {
                        0 => OpIR::UnhandledErr { site_id: site_seq },
                        1 => {
                            let tid = u.int_in_range(0..=(n_tuples as u32 - 1))?;
                            let n_comp = u.int_in_range(0..=FUZZ_MAX_COMPANIONS)?;
                            let mut companions = Vec::with_capacity(n_comp);
                            for _ in 0..n_comp {
                                companions.push(u.int_in_range(0..=(n_slots as u32 - 1))?);
                            }
                            OpIR::BindTuple {
                                site_id: site_seq,
                                tuple_id: tid,
                                err_slot: tuples[tid as usize].err_slot,
                                companions,
                            }
                        }
                        2 => OpIR::BindErr {
                            site_id: site_seq,
                            err_slot: slot_a,
                        },
                        3 => {
                            let src_slot = if u.arbitrary::<bool>()? {
                                slot_b
                            } else {
                                NONE_U32
                            };
                            OpIR::AssignSlot {
                                site_id: site_seq,
                                dst_slot: slot_a,
                                src_slot,
                                nil_hint: u.int_in_range(0..=3)?,
                                writable_hint: u.int_in_range(0..=1)?,
                            }
                        }
                        4 => {
                            let callee_idx = match scc_mode {
                                1 => ((fi + 1) % n_funcs) as u32,
                                2 => ((fi ^ 1) % n_funcs) as u32,
                                3 => {
                                    if oi % 2 == 0 {
                                        fi as u32
                                    } else {
                                        ((fi + n_funcs - 1) % n_funcs) as u32
                                    }
                                }
                                _ => u.int_in_range(0..=(n_funcs as u32 - 1))?,
                            };
                            OpIR::CallConcretePtr {
                                site_id: site_seq,
                                dst_slot: slot_a,
                                callee_idx,
                            }
                        }
                        5 => OpIR::ObserveErr {
                            site_id: site_seq,
                            slot: slot_a,
                        },
                        6 => OpIR::UseCompanion {
                            site_id: site_seq,
                            slot: slot_a,
                        },
                        7 => OpIR::ShadowErr {
                            site_id: site_seq,
                            inner_slot: slot_a,
                            outer_slot: slot_b,
                        },
                        8 => OpIR::BoxConcreteErr {
                            site_id: site_seq,
                            ptr_slot: slot_a,
                        },
                        9 => OpIR::MarkWritable {
                            site_id: site_seq,
                            res_slot: slot_a,
                        },
                        _ => OpIR::UnhandledClose {
                            site_id: site_seq,
                            res_slot: slot_a,
                            is_defer: u.arbitrary::<bool>()?,
                        },
                    };
                    ops.push(op);
                }

                site_seq = site_seq.wrapping_add(1);
                let term = match u.int_in_range(0..=3)? {
                    0 => Terminator::Jump {
                        target: u.int_in_range(0..=(n_blocks as u32 - 1))?,
                    },
                    1 => {
                        let cond_kind = u.int_in_range(0..=3)?;
                        let cond_slot = if cond_kind == COND_OPAQUE {
                            NONE_U32
                        } else {
                            u.int_in_range(0..=(n_slots as u32 - 1))?
                        };
                        Terminator::Cond {
                            true_bb: u.int_in_range(0..=(n_blocks as u32 - 1))?,
                            false_bb: u.int_in_range(0..=(n_blocks as u32 - 1))?,
                            cond_kind,
                            cond_slot,
                        }
                    }
                    2 => {
                        let ret_slot = if u.arbitrary::<bool>()? {
                            u.int_in_range(0..=(n_slots as u32 - 1))?
                        } else {
                            NONE_U32
                        };
                        Terminator::Return {
                            site_id: site_seq,
                            ret_slot,
                            flags: u.arbitrary::<u8>()?
                                & (RET_LITERAL_NIL_ERR | RET_CONCRETE_LITERAL_NIL),
                        }
                    }
                    _ => Terminator::Stop,
                };

                blocks.push(BlockIR { phis, ops, term });
            }

            funcs.push(FuncIR {
                flags,
                slot_flags,
                tuples,
                blocks,
            });
        }

        Ok(StructuredPackage {
            funcs,
            cancel_budget,
        })
    }
}

fuzz_target!(|pkg: StructuredPackage| {
    let funcs = pkg.funcs;
    assert!(funcs.len() <= MAX_FUNCS);
    for func in &funcs {
        assert!(func.blocks.len() <= MAX_BLOCKS);
        assert!(func.slot_flags.len() <= MAX_SLOTS);
        let cells = (func.blocks.len() as u64).saturating_mul(func.slot_flags.len() as u64);
        assert!(cells <= MAX_STATE_CELLS_PER_FUNC);
    }

    let frame = encode_package(&funcs);
    let decoded = decode_package(&frame).expect("encode_package output must decode cleanly");
    assert_eq!(decoded.len(), funcs.len());

    let direct = solve_package(&funcs, &mut || true);
    let framed = solve_frame(&frame, || true);

    match (direct, framed) {
        (Ok(res), Ok(resp_bytes)) => {
            assert_eq!(
                encode_result(&res),
                resp_bytes,
                "solve_package and solve_frame diverged"
            );
        }
        (Err(e1), Err(e2)) => {
            assert_ne!(
                e1,
                SolveError::Cancelled,
                "uncancelled solve_package must not return SolveError::Cancelled"
            );
            assert_eq!(
                e1, e2,
                "solve_package and solve_frame returned different errors"
            );
        }
        (d, f) => {
            panic!("solve_package ({d:?}) and solve_frame ({f:?}) disagreed on validity");
        }
    }

    if let Some(budget) = pkg.cancel_budget {
        let mut rem_direct = budget;
        let cancelled_direct = solve_package(&funcs, &mut || {
            if rem_direct == 0 {
                false
            } else {
                rem_direct -= 1;
                true
            }
        });
        let mut rem_framed = budget;
        let cancelled_framed = solve_frame(&frame, || {
            if rem_framed == 0 {
                false
            } else {
                rem_framed -= 1;
                true
            }
        });

        match (&cancelled_direct, &cancelled_framed) {
            (Ok(res), Ok(resp_bytes)) => {
                assert_eq!(
                    encode_result(res),
                    *resp_bytes,
                    "countdown-cancelled solve_package and solve_frame diverged"
                );
            }
            (Err(e1), Err(e2)) => {
                assert_eq!(
                    e1, e2,
                    "countdown-cancelled solve_package and solve_frame returned different errors"
                );
            }
            (d, f) => {
                panic!(
                    "countdown-cancelled solve_package ({d:?}) and solve_frame ({f:?}) disagreed on validity"
                );
            }
        }

        if budget == 0 {
            assert_eq!(
                cancelled_direct.err(),
                Some(SolveError::Cancelled),
                "zero cancellation budget must cancel a non-empty package"
            );
        }
    }
});
