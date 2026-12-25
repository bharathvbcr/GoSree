//! Constants duplicated across `rust/gosree-errsolve/src/lib.rs` and
//! `internal/gusseterr/wire.go` must stay in exact lockstep.
//!
//! Deliberately textual on the Go side: it reads `Name = value` lines from
//! `internal/gusseterr/wire.go` and fails loudly on any missing or mismatched
//! constant.

use std::fs;
use std::path::Path;

use gosree_errsolve::{
    COMPANION_WIRE_BYTES, DECODED_BLOCK_BYTES, DECODED_COMPANION_BYTES, DECODED_FUNC_BYTES,
    DECODED_OP_BYTES, DECODED_PHI_BYTES, DECODED_PHI_EDGE_BYTES, DECODED_TUPLE_BYTES, MAX_BLOCKS,
    MAX_COMPANIONS, MAX_DECODED_BYTES, MAX_FRAME_BYTES, MAX_FUNCS, MAX_ITERATIONS_PER_FUNC,
    MAX_OPS_PER_BLOCK, MAX_PHIS_PER_BLOCK, MAX_PHI_ARITY, MAX_RESPONSE_BYTES, MAX_SLOTS,
    MAX_STATE_CELLS_PER_FUNC, MAX_TUPLES, MIN_BLOCK_WIRE_BYTES, MIN_FUNC_WIRE_BYTES,
    MIN_OP_WIRE_BYTES, MIN_PHI_WIRE_BYTES, PHASE1_WORK_FACTOR, PHASE1_WORK_FLOOR,
    PHI_EDGE_WIRE_BYTES, TUPLE_WIRE_BYTES,
};

fn read_repo_file(rel: &str) -> String {
    let path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../..")
        .join(rel);
    fs::read_to_string(&path).unwrap_or_else(|e| panic!("failed to read {path:?}: {e}"))
}

/// Evaluates the Go constant expressions used in `wire.go`:
/// decimal integers with optional `_` separators and `1 << N` bit shifts.
fn eval(expr: &str) -> u64 {
    let e = expr
        .trim()
        .trim_start_matches('(')
        .trim_end_matches(')')
        .trim();
    if let Some((l, r)) = e.split_once("<<") {
        return eval(l) << eval(r);
    }
    let cleaned: String = e.chars().filter(|&c| c != '_').collect();
    cleaned
        .parse::<u64>()
        .unwrap_or_else(|_| panic!("cannot evaluate Go constant expression {expr:?}"))
}

fn go_const(src: &str, name: &str) -> u64 {
    for line in src.lines() {
        let l = line.trim();
        let l = l.strip_prefix("const ").unwrap_or(l).trim_start();
        if let Some(rest) = l.strip_prefix(name) {
            // Ensure exact identifier boundary (not a prefix of another constant).
            if rest.starts_with(|c: char| c.is_ascii_alphanumeric() || c == '_') {
                continue;
            }
            let rest = rest.trim_start();
            if let Some(v) = rest.strip_prefix('=') {
                let expr = v.split("//").next().unwrap_or(v);
                return eval(expr);
            }
        }
    }
    panic!("no Go const {name} found in internal/gusseterr/wire.go")
}

#[test]
fn wire_and_limit_constants_match_go() {
    let wire_go = read_repo_file("internal/gusseterr/wire.go");

    let pairs: &[(&str, &str, u64)] = &[
        // 7 wire-record minimum byte sizes
        (
            "minFuncWireBytes",
            "MIN_FUNC_WIRE_BYTES",
            MIN_FUNC_WIRE_BYTES as u64,
        ),
        (
            "tupleWireBytes",
            "TUPLE_WIRE_BYTES",
            TUPLE_WIRE_BYTES as u64,
        ),
        (
            "minBlockWireBytes",
            "MIN_BLOCK_WIRE_BYTES",
            MIN_BLOCK_WIRE_BYTES as u64,
        ),
        (
            "minPhiWireBytes",
            "MIN_PHI_WIRE_BYTES",
            MIN_PHI_WIRE_BYTES as u64,
        ),
        (
            "phiEdgeWireBytes",
            "PHI_EDGE_WIRE_BYTES",
            PHI_EDGE_WIRE_BYTES as u64,
        ),
        (
            "minOpWireBytes",
            "MIN_OP_WIRE_BYTES",
            MIN_OP_WIRE_BYTES as u64,
        ),
        (
            "companionWireBytes",
            "COMPANION_WIRE_BYTES",
            COMPANION_WIRE_BYTES as u64,
        ),
        // 12 solver and frame limits
        ("MaxFuncs", "MAX_FUNCS", MAX_FUNCS as u64),
        ("MaxSlots", "MAX_SLOTS", MAX_SLOTS as u64),
        ("MaxTuples", "MAX_TUPLES", MAX_TUPLES as u64),
        ("MaxBlocks", "MAX_BLOCKS", MAX_BLOCKS as u64),
        (
            "MaxPhisPerBlock",
            "MAX_PHIS_PER_BLOCK",
            MAX_PHIS_PER_BLOCK as u64,
        ),
        ("MaxPhiArity", "MAX_PHI_ARITY", MAX_PHI_ARITY as u64),
        (
            "MaxOpsPerBlock",
            "MAX_OPS_PER_BLOCK",
            MAX_OPS_PER_BLOCK as u64,
        ),
        ("MaxCompanions", "MAX_COMPANIONS", MAX_COMPANIONS as u64),
        (
            "MaxIterationsPerFunc",
            "MAX_ITERATIONS_PER_FUNC",
            MAX_ITERATIONS_PER_FUNC as u64,
        ),
        (
            "MaxStateCells",
            "MAX_STATE_CELLS_PER_FUNC",
            MAX_STATE_CELLS_PER_FUNC,
        ),
        ("MaxFrameBytes", "MAX_FRAME_BYTES", MAX_FRAME_BYTES as u64),
        ("MaxDecodedBytes", "MAX_DECODED_BYTES", MAX_DECODED_BYTES),
        // 7 decoded-size cost model constants
        ("DecodedFuncBytes", "DECODED_FUNC_BYTES", DECODED_FUNC_BYTES),
        (
            "DecodedTupleBytes",
            "DECODED_TUPLE_BYTES",
            DECODED_TUPLE_BYTES,
        ),
        (
            "DecodedBlockBytes",
            "DECODED_BLOCK_BYTES",
            DECODED_BLOCK_BYTES,
        ),
        ("DecodedPhiBytes", "DECODED_PHI_BYTES", DECODED_PHI_BYTES),
        (
            "DecodedPhiEdgeBytes",
            "DECODED_PHI_EDGE_BYTES",
            DECODED_PHI_EDGE_BYTES,
        ),
        ("DecodedOpBytes", "DECODED_OP_BYTES", DECODED_OP_BYTES),
        (
            "DecodedCompanionBytes",
            "DECODED_COMPANION_BYTES",
            DECODED_COMPANION_BYTES,
        ),
        // 3 response and phase-1 budget constants
        (
            "MaxResponseBytes",
            "MAX_RESPONSE_BYTES",
            MAX_RESPONSE_BYTES as u64,
        ),
        ("Phase1WorkFactor", "PHASE1_WORK_FACTOR", PHASE1_WORK_FACTOR),
        ("Phase1WorkFloor", "PHASE1_WORK_FLOOR", PHASE1_WORK_FLOOR),
    ];

    assert_eq!(
        pairs.len(),
        29,
        "expected all 29 mirrored wire/limit/decoded-size constants"
    );

    for &(go_name, rust_name, rust_val) in pairs {
        let go_val = go_const(&wire_go, go_name);
        assert_eq!(
            go_val, rust_val,
            "internal/gusseterr/wire.go `{go_name}` ({go_val}) disagrees with Rust `{rust_name}` ({rust_val})"
        );
    }
}
