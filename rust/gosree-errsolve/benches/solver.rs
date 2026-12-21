//! Zero-dependency `benchstat`-compatible benchmark harness for `gosree-errsolve`.
//!
//! Measures pure Rust solver latency on adversarial call graphs and synthetic
//! multi-function CFGs without Go marshaling or Gusset FFI overhead:
//!
//! * `hub_chain`: caller-first hub calling every member of a 1,024-function chain
//!   (mirrors `hubChain(n, true, true, false)` in `internal/gusseterr/phase1_cost_test.go`).
//! * `hub_chain_closed`: closed-cycle hub and 512-function chain
//!   (mirrors `hubChain(n, true, true, true)`).
//! * `hub_ladder`: 64-function dense mutual-call ladder within the work budget
//!   (mirrors `hubLadder(n)` in `internal/gusseterr/phase1_cost_test.go`).
//! * `scattered_two_chain`: 2,048-function permuted two-chain package with `ERR004`
//!   (mirrors `scatteredTwoChainPackage` in `internal/gusseterr/scale_test.go`).
//! * `synthetic_mixed_cfg`: deterministic 50-function x 12-block multi-function CFG
//!   exercising `ERR001`–`ERR005` operations, phis, branches, and back-edge loops.
//!
//! # Interleaving & Output
//!
//! Runs a discarded warmup round 0 across all arms, then interleaved ABBA rounds
//! (`1..=rounds`, odd rounds forward, even rounds reversed). Emits grouped
//! `BenchmarkSolver/<arm>\t<iters>\t<ns> ns/op` lines accepted directly by `benchstat`.
//!
//! ```text
//! cargo bench --manifest-path rust/Cargo.toml --locked -p gosree-errsolve
//! cargo bench --manifest-path rust/Cargo.toml --locked -p gosree-errsolve -- --rounds 10
//! ```

#![forbid(unsafe_code)]

use gosree_errsolve::*;
use std::hint::black_box;
use std::time::{Duration, Instant};

/// Minimum round count: `benchstat` requires at least 6 samples for a confidence interval.
const MIN_ROUNDS: u32 = 6;
const DEFAULT_ROUNDS: u32 = 10;

struct Config {
    rounds: u32,
    iters_override: Option<u32>,
}

fn fail(msg: &str) -> ! {
    eprintln!("solver bench: {msg}");
    std::process::exit(1);
}

fn parse_positive(flag: &str, value: Option<String>) -> u32 {
    match value.as_deref().map(str::parse::<u32>) {
        Some(Ok(n)) if n > 0 => n,
        _ => fail(&format!("{flag} needs a positive integer")),
    }
}

fn parse_args() -> Config {
    let mut cfg = Config {
        rounds: DEFAULT_ROUNDS,
        iters_override: None,
    };
    let mut args = std::env::args().skip(1);
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "--bench" => {}
            "--rounds" => cfg.rounds = parse_positive("--rounds", args.next()),
            "--iters" => cfg.iters_override = Some(parse_positive("--iters", args.next())),
            other => fail(&format!(
                "unknown argument {other}; usage: solver [--rounds N] [--iters N]"
            )),
        }
    }
    if cfg.rounds < MIN_ROUNDS {
        fail(&format!(
            "--rounds {} is below the floor of {MIN_ROUNDS}: benchstat requires at least 6 samples",
            cfg.rounds
        ));
    }
    cfg
}

/// Mirrors `hubChain(n, hubFirst, callersFirst, closed)` in `internal/gusseterr/phase1_cost_test.go`.
fn hub_chain(n: usize, hub_first: bool, callers_first: bool, closed: bool) -> Vec<FuncIR> {
    let m = n - 1;
    let hub = if hub_first { 0 } else { n - 1 };
    let member = |j: usize| -> usize {
        if hub_first {
            j + 1
        } else {
            j
        }
    };
    let pos = |j: usize| -> usize {
        if callers_first {
            member(m - 1 - j)
        } else {
            member(j)
        }
    };

    let mut funcs: Vec<Option<FuncIR>> = vec![None; n];
    let mut hub_ops = Vec::with_capacity(m + 1);
    for j in 0..m {
        hub_ops.push(OpIR::CallConcretePtr {
            site_id: (j + 1) as u32,
            dst_slot: 0,
            callee_idx: pos(j) as u32,
        });
    }
    hub_ops.push(OpIR::AssignSlot {
        site_id: (m + 1) as u32,
        dst_slot: 1,
        src_slot: NONE_U32,
        nil_hint: ASSIGN_NIL_NON_NIL,
        writable_hint: 0,
        synthetic_copy: 0,
    });
    funcs[hub] = Some(FuncIR {
        flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
        slot_flags: vec![0, 0],
        tuples: vec![],
        paths: vec![],
        closure_effects: vec![],
        blocks: vec![BlockIR {
            phis: vec![],
            ops: hub_ops,
            term: Terminator::Return {
                site_id: 1,
                ret_slot: 1,
                flags: 0,
            },
        }],
    });

    for j in 0..m {
        let func = if j == 0 {
            let mut ops = Vec::new();
            if closed {
                ops.push(OpIR::CallConcretePtr {
                    site_id: 1,
                    dst_slot: 0,
                    callee_idx: hub as u32,
                });
            }
            FuncIR {
                flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
                slot_flags: vec![0],
                tuples: vec![],
                paths: vec![],
                closure_effects: vec![],
                blocks: vec![BlockIR {
                    phis: vec![],
                    ops,
                    term: Terminator::Return {
                        site_id: 2,
                        ret_slot: NONE_U32,
                        flags: RET_CONCRETE_LITERAL_NIL,
                    },
                }],
            }
        } else {
            FuncIR {
                flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
                slot_flags: vec![0],
                tuples: vec![],
                paths: vec![],
                closure_effects: vec![],
                blocks: vec![BlockIR {
                    phis: vec![],
                    ops: vec![OpIR::CallConcretePtr {
                        site_id: 1,
                        dst_slot: 0,
                        callee_idx: pos(j - 1) as u32,
                    }],
                    term: Terminator::Return {
                        site_id: 2,
                        ret_slot: 0,
                        flags: 0,
                    },
                }],
            }
        };
        funcs[pos(j)] = Some(func);
    }

    funcs
        .into_iter()
        .map(|f| f.expect("every hub_chain index placed"))
        .collect()
}

/// Mirrors `hubLadder(n)` in `internal/gusseterr/phase1_cost_test.go`.
fn hub_ladder(n: usize) -> Vec<FuncIR> {
    let m = n - 1;
    let mut funcs = Vec::with_capacity(n);

    let mut hub_ops = Vec::with_capacity(m + 1);
    for j in 1..=m {
        hub_ops.push(OpIR::CallConcretePtr {
            site_id: j as u32,
            dst_slot: 0,
            callee_idx: j as u32,
        });
    }
    hub_ops.push(OpIR::AssignSlot {
        site_id: (m + 1) as u32,
        dst_slot: 1,
        src_slot: NONE_U32,
        nil_hint: ASSIGN_NIL_NON_NIL,
        writable_hint: 0,
        synthetic_copy: 0,
    });
    funcs.push(FuncIR {
        flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
        slot_flags: vec![0, 0],
        tuples: vec![],
        paths: vec![],
        closure_effects: vec![],
        blocks: vec![BlockIR {
            phis: vec![],
            ops: hub_ops,
            term: Terminator::Return {
                site_id: 1,
                ret_slot: 1,
                flags: 0,
            },
        }],
    });

    for j in 1..=m {
        let mut ops = vec![OpIR::CallConcretePtr {
            site_id: 1,
            dst_slot: 0,
            callee_idx: 0,
        }];
        if j > 1 {
            ops.push(OpIR::CallConcretePtr {
                site_id: 2,
                dst_slot: 1,
                callee_idx: (j - 1) as u32,
            });
        }
        let term = if j < m {
            ops.push(OpIR::CallConcretePtr {
                site_id: 3,
                dst_slot: 2,
                callee_idx: (j + 1) as u32,
            });
            Terminator::Return {
                site_id: 4,
                ret_slot: 2,
                flags: 0,
            }
        } else {
            Terminator::Return {
                site_id: 4,
                ret_slot: NONE_U32,
                flags: RET_CONCRETE_LITERAL_NIL,
            }
        };
        funcs.push(FuncIR {
            flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
            slot_flags: vec![0, 0, 0],
            tuples: vec![],
            paths: vec![],
            closure_effects: vec![],
            blocks: vec![BlockIR {
                phis: vec![],
                ops,
                term,
            }],
        });
    }
    funcs
}

/// Mirrors `scatteredTwoChainPackage(n)` in `internal/gusseterr/scale_test.go`.
fn scattered_two_chain_package(n: usize) -> Vec<FuncIR> {
    assert!(n.is_multiple_of(2) && !n.is_multiple_of(7919));
    let pos = |k: usize| -> usize { (k * 7919) % n };
    let half = n / 2;
    let mut funcs: Vec<Option<FuncIR>> = vec![None; n];
    for k in 0..n {
        let is_a = k < half;
        let end = if is_a { half - 1 } else { n - 1 };
        funcs[pos(k)] = Some(if k == end && is_a {
            FuncIR {
                flags: FUNC_RETURNS_CONCRETE_ERR_PTR | FUNC_EXTERNAL_MAY_NIL,
                slot_flags: vec![],
                tuples: vec![],
                paths: vec![],
                closure_effects: vec![],
                blocks: vec![],
            }
        } else if k == end {
            FuncIR {
                flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
                slot_flags: vec![0],
                tuples: vec![],
                paths: vec![],
                closure_effects: vec![],
                blocks: vec![BlockIR {
                    phis: vec![],
                    ops: vec![OpIR::AssignSlot {
                        site_id: 1,
                        dst_slot: 0,
                        src_slot: NONE_U32,
                        nil_hint: ASSIGN_NIL_NON_NIL,
                        writable_hint: 0,
                        synthetic_copy: 0,
                    }],
                    term: Terminator::Return {
                        site_id: 2,
                        ret_slot: 0,
                        flags: 0,
                    },
                }],
            }
        } else {
            FuncIR {
                flags: FUNC_RETURNS_CONCRETE_ERR_PTR,
                slot_flags: vec![0],
                tuples: vec![],
                paths: vec![],
                closure_effects: vec![],
                blocks: vec![BlockIR {
                    phis: vec![],
                    ops: vec![
                        OpIR::CallConcretePtr {
                            site_id: 1,
                            dst_slot: 0,
                            callee_idx: pos(k + 1) as u32,
                        },
                        OpIR::BoxConcreteErr {
                            site_id: 3,
                            ptr_slot: 0,
                        },
                    ],
                    term: Terminator::Return {
                        site_id: 2,
                        ret_slot: 0,
                        flags: 0,
                    },
                }],
            }
        });
    }
    funcs
        .into_iter()
        .map(|f| f.expect("every scattered index placed"))
        .collect()
}

/// Deterministic zero-dependency SplitMix64 PRNG for synthetic CFG generation.
struct Rng(u64);

impl Rng {
    fn new(seed: u64) -> Self {
        Self(seed)
    }

    fn next_u64(&mut self) -> u64 {
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        z ^ (z >> 31)
    }

    fn next_usize(&mut self, bound: usize) -> usize {
        (self.next_u64() as usize) % bound
    }
}

/// Builds a deterministic multi-function package with mixed `ERR001`–`ERR005` operations,
/// phi joins, conditional branches, and back-edge loops.
fn synthetic_mixed_cfg(n_funcs: usize, n_blocks: usize) -> Vec<FuncIR> {
    let mut rng = Rng::new(0x60ca_9001_9052_ee42);
    let mut funcs = Vec::with_capacity(n_funcs);
    let mut site_seq: u32 = 1;

    for fi in 0..n_funcs {
        let mut flags = FUNC_RETURNS_ERROR;
        if fi % 2 == 0 {
            flags |= FUNC_RETURNS_CONCRETE_ERR_PTR;
        }
        let n_slots = 6 + rng.next_usize(6);
        let mut slot_flags = vec![0u8; n_slots];
        slot_flags[0] = SLOT_IS_ERROR;
        slot_flags[1] = SLOT_IS_ERROR;
        slot_flags[2] = SLOT_INIT_MAY_NIL_PARAM;
        slot_flags[3] = SLOT_INIT_WRITABLE;

        let tuples = vec![
            TupleMeta {
                err_slot: 0,
                call_site_id: site_seq,
                flags: 0,
            },
            TupleMeta {
                err_slot: 1,
                call_site_id: site_seq + 1,
                flags: TUPLE_ERR_BLANKED,
            },
        ];
        site_seq += 2;

        let mut blocks = Vec::with_capacity(n_blocks);
        for bi in 0..n_blocks {
            let mut phis = Vec::new();
            if bi > 1 && bi % 3 == 0 {
                phis.push(PhiIR {
                    dst_slot: 4,
                    incoming: vec![((bi - 1) as u32, 4), ((bi - 2) as u32, 5)],
                });
            }

            let mut ops = Vec::with_capacity(5);
            let n_ops = 3 + rng.next_usize(4);
            for _ in 0..n_ops {
                site_seq += 1;
                let s_a = rng.next_usize(n_slots) as u32;
                let s_b = rng.next_usize(n_slots) as u32;
                let op = match rng.next_usize(11) {
                    0 => OpIR::UnhandledErr { site_id: site_seq },
                    1 => OpIR::BindTuple {
                        site_id: site_seq,
                        tuple_id: (rng.next_usize(2)) as u32,
                        err_slot: (rng.next_usize(2)) as u32,
                        companions: vec![4],
                    },
                    2 => OpIR::BindErr {
                        site_id: site_seq,
                        err_slot: (rng.next_usize(2)) as u32,
                    },
                    3 => OpIR::AssignSlot {
                        site_id: site_seq,
                        dst_slot: s_a,
                        src_slot: if rng.next_usize(2) == 0 {
                            s_b
                        } else {
                            NONE_U32
                        },
                        nil_hint: (rng.next_usize(4)) as u8,
                        writable_hint: 0,
                        synthetic_copy: 0,
                    },
                    4 => OpIR::CallConcretePtr {
                        site_id: site_seq,
                        dst_slot: s_a,
                        callee_idx: ((fi + 1 + rng.next_usize(3)) % n_funcs) as u32,
                    },
                    5 => OpIR::ObserveErr {
                        site_id: site_seq,
                        slot: (rng.next_usize(2)) as u32,
                    },
                    6 => OpIR::UseCompanion {
                        site_id: site_seq,
                        slot: 4,
                    },
                    7 => OpIR::ShadowErr {
                        site_id: site_seq,
                        inner_slot: 1,
                        outer_slot: 0,
                    },
                    8 => OpIR::BoxConcreteErr {
                        site_id: site_seq,
                        ptr_slot: 2,
                    },
                    9 => OpIR::MarkWritable {
                        site_id: site_seq,
                        res_slot: 3,
                        path_id: NONE_U32,
                    },
                    _ => OpIR::UnhandledClose {
                        site_id: site_seq,
                        res_slot: 3,
                        is_defer: rng.next_usize(2) == 0,
                        path_id: NONE_U32,
                        defer_scope_func_idx: NONE_U32,
                        defer_scope_slot: NONE_U32,
                    },
                };
                ops.push(op);
            }

            site_seq += 1;
            let term = if bi + 1 == n_blocks {
                Terminator::Return {
                    site_id: site_seq,
                    ret_slot: 2,
                    flags: if fi % 4 == 0 {
                        RET_CONCRETE_LITERAL_NIL
                    } else if fi % 4 == 1 {
                        RET_LITERAL_NIL_ERR
                    } else {
                        0
                    },
                }
            } else {
                match rng.next_usize(4) {
                    0 => {
                        let target = if bi > 1 && rng.next_usize(5) == 0 {
                            (bi - 1) as u32
                        } else {
                            (bi + 1) as u32
                        };
                        Terminator::Jump { target }
                    }
                    1 | 2 => Terminator::Cond {
                        true_bb: (bi + 1) as u32,
                        false_bb: (rng.next_usize(n_blocks)) as u32,
                        cond_kind: (rng.next_usize(4)) as u8,
                        cond_slot: (rng.next_usize(2)) as u32,
                    },
                    _ => Terminator::Jump {
                        target: (bi + 1) as u32,
                    },
                }
            };
            blocks.push(BlockIR { phis, ops, term });
        }

        funcs.push(FuncIR {
            flags,
            slot_flags,
            tuples,
            paths: vec![],
            closure_effects: vec![],
            blocks,
        });
    }
    funcs
}

#[derive(Clone, Copy)]
enum Arm {
    HubChain,
    HubChainClosed,
    HubLadder,
    ScatteredTwoChain,
    SyntheticMixedCfg,
}

const ARMS: [Arm; 5] = [
    Arm::HubChain,
    Arm::HubChainClosed,
    Arm::HubLadder,
    Arm::ScatteredTwoChain,
    Arm::SyntheticMixedCfg,
];

impl Arm {
    fn name(self) -> &'static str {
        match self {
            Arm::HubChain => "hubChain",
            Arm::HubChainClosed => "hubChainClosed",
            Arm::HubLadder => "hubLadder",
            Arm::ScatteredTwoChain => "scatteredTwoChainPackage",
            Arm::SyntheticMixedCfg => "syntheticMixedCFG",
        }
    }

    fn default_iters(self) -> u32 {
        match self {
            Arm::HubChain => 50,
            Arm::HubChainClosed => 40,
            Arm::HubLadder => 20,
            Arm::ScatteredTwoChain => 30,
            Arm::SyntheticMixedCfg => 40,
        }
    }

    fn build(self) -> Vec<FuncIR> {
        match self {
            Arm::HubChain => hub_chain(1024, true, true, false),
            Arm::HubChainClosed => hub_chain(512, true, true, true),
            Arm::HubLadder => hub_ladder(64),
            Arm::ScatteredTwoChain => scattered_two_chain_package(2048),
            Arm::SyntheticMixedCfg => synthetic_mixed_cfg(50, 12),
        }
    }
}

fn round_order(round: u32) -> Vec<Arm> {
    let mut order = ARMS.to_vec();
    if round.is_multiple_of(2) {
        order.reverse();
    }
    order
}

fn time_solve(funcs: &[FuncIR], iters: u32) -> Duration {
    let started = Instant::now();
    for _ in 0..iters {
        let res = solve_package(black_box(funcs), &mut || true)
            .unwrap_or_else(|e| fail(&format!("solve_package failed: {e}")));
        black_box(res.findings.len());
        black_box(res.may_return_nil.len());
    }
    started.elapsed()
}

fn main() {
    let cfg = parse_args();
    let payloads: Vec<Vec<FuncIR>> = ARMS.iter().map(|arm| arm.build()).collect();
    let iters: Vec<u32> = ARMS
        .iter()
        .map(|arm| cfg.iters_override.unwrap_or_else(|| arm.default_iters()))
        .collect();

    // Round 0: warmup across every arm, discarded.
    for (idx, payload) in payloads.iter().enumerate() {
        let _ = time_solve(payload, iters[idx]);
    }

    let mut samples: Vec<Vec<Duration>> = vec![Vec::with_capacity(cfg.rounds as usize); ARMS.len()];
    let mut orders: Vec<String> = Vec::with_capacity(cfg.rounds as usize);
    for round in 1..=cfg.rounds {
        let order = round_order(round);
        let names: Vec<&str> = order.iter().map(|arm| arm.name()).collect();
        orders.push(format!(
            "# gosree-bench-rust-round-{round}: {}",
            names.join(" ")
        ));
        for arm in order {
            let idx = arm as usize;
            let elapsed = time_solve(&payloads[idx], iters[idx]);
            samples[idx].push(elapsed);
        }
    }

    println!(
        "# gosree-bench-rust-order: {} rounds after a discarded round 0; each round ran every \
         arm once; order alternates (odd rounds as listed, even rounds reversed)",
        cfg.rounds
    );
    for line in &orders {
        println!("{line}");
    }
    for (idx, (arm, runs)) in ARMS.iter().zip(&samples).enumerate() {
        let n = iters[idx];
        for elapsed in runs {
            let ns = elapsed.as_secs_f64() * 1e9 / f64::from(n);
            println!("BenchmarkSolver/{}\t{n}\t{ns:.1} ns/op", arm.name());
        }
    }
}
