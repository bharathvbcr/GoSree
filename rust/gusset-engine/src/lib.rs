//! Gusset umbrella staticlib (`libgusset.a`) for GoSree (`gosree`).
//!
//! Per Gusset R14, a Go binary links exactly one Rust staticlib (`libgusset.a`),
//! which owns the `Counting<System>` global allocator and registers the
//! error-discipline CFG solver (`"solver"`) and intentional panic self-test
//! engine (`"selftest"`) automatically via `gusset_core::export_engines!`.

use gusset_core::{Counting, JobContext};

/// Tracks every Rust heap allocation in the host Go process so `gusset.Stats()`
/// and `gusset.AdviseMemoryLimit()` reflect actual Rust memory usage.
#[global_allocator]
static ALLOCATOR: Counting<std::alloc::System> = Counting::new(std::alloc::System);

fn solve_handler(ctx: &JobContext, input: &[u8]) -> Result<Vec<u8>, String> {
    ctx.check()
        .map_err(|reason| format!("cancelled: {reason:?}"))?;
    gosree_errsolve::solve_frame(input, || ctx.check().is_ok()).map_err(|err| err.wire_message())
}

fn selftest_panic_handler(_ctx: &JobContext, _input: &[u8]) -> Result<Vec<u8>, String> {
    panic!("gosree gusset self-test panic");
}

gusset_core::export_engines!(
    ("solver", solve_handler),
    ("selftest", selftest_panic_handler),
);

#[cfg(test)]
mod tests {
    #[test]
    fn exported_opcodes_are_nonzero_and_distinct() {
        let solver = gusset_core::engine_opcode("solver");
        let selftest = gusset_core::engine_opcode("selftest");
        assert_ne!(solver, 0);
        assert_ne!(selftest, 0);
        assert_ne!(solver, selftest);
    }

    #[test]
    fn solve_roundtrip_from_umbrella() {
        let frame = gosree_errsolve::encode_package(&[]);
        let resp = gosree_errsolve::solve_frame(&frame, || true).expect("empty solve");
        assert_eq!(&resp[0..4], b"GSR1");
    }
}
