//! Gusset umbrella staticlib (`libgusset.a`) for GoSree (`gosree`).
//!
//! Per Gusset R14, a Go binary links exactly one Rust staticlib (`libgusset.a`),
//! which owns the `Counting<System>` global allocator and registers the
//! error-discipline CFG solver (`"solver"`) and intentional panic self-test
//! engine (`"selftest"`) automatically via `gusset_core::export_engines!`.

// Gusset R2: Enforce panic = "unwind" at compile time inside the umbrella crate.
// Cargo omits profile-level panic overrides (e.g. CARGO_PROFILE_RELEASE_PANIC=abort)
// from CARGO_CFG_PANIC in build.rs, and GoSree may pin an older Gusset commit.
#[cfg(not(panic = "unwind"))]
compile_error!(
    "gosree-gusset-engine requires panic = 'unwind'; building without stack unwinding disables the Gusset panic firewall (R2)."
);

use gusset_core::{Counting, JobContext};

/// Tracks every Rust heap allocation in the host Go process so `gusset.Stats()`
/// and `gusset.AdviseMemoryLimit()` reflect actual Rust memory usage.
#[global_allocator]
static ALLOCATOR: Counting<std::alloc::System> = Counting::new(std::alloc::System);

fn solve_handler(ctx: &JobContext, input: &[u8]) -> Result<Vec<u8>, String> {
    ctx.check().map_err(|_| "job cancelled".to_string())?;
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
    use gusset_core::ffi::{gusset_init, gusset_status_free, gusset_take};
    use gusset_core::pool::JobResult;
    use gusset_core::{
        engine_opcode, register_engine, CallHeader, CancelReason, FfiStatus, Handle, FFI_ERR,
        FFI_OK,
    };
    use std::io::Read;
    use std::os::fd::IntoRawFd;
    use std::sync::Arc;

    fn read_ticket(r: &mut std::io::PipeReader) -> u64 {
        let mut buf = [0u8; 8];
        r.read_exact(&mut buf).expect("read completion ticket");
        u64::from_ne_bytes(buf)
    }

    fn take_code_and_msg(handle: &Arc<Handle>, ticket: u64) -> (i32, String) {
        let raw = Arc::as_ptr(handle) as *mut Handle;
        let (mut buf_id, mut out_ptr, mut out_len) = (0u64, std::ptr::null_mut(), 0usize);
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` comes from a live `Arc<Handle>` borrowed for this call, and
        // `gusset_take` only reads it as `&Handle`. `buf_id`, `out_ptr`, `out_len` and
        // `st` are locals, so every out-pointer is valid and writable (its `# Safety`).
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                &mut st,
            )
        };
        let msg = if st.msg.is_null() {
            String::new()
        } else {
            // SAFETY: `st.msg` is non-null here and was set by `gusset_take` to a
            // Rust-allocated message of `st.msg_len` bytes, live until
            // `gusset_status_free` below.
            String::from_utf8_lossy(unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) })
                .into_owned()
        };
        // SAFETY: `st` is a valid local `FfiStatus`, freed exactly once.
        unsafe { gusset_status_free(&mut st) };
        (rc, msg)
    }

    #[test]
    fn exported_opcodes_are_nonzero_and_distinct() {
        let solver = engine_opcode("solver");
        let selftest = engine_opcode("selftest");
        assert_ne!(solver, 0);
        assert_ne!(selftest, 0);
        assert_ne!(solver, selftest);
    }

    #[test]
    fn init_is_idempotent_and_succeeds() {
        // SAFETY: `gusset_init` takes no pointers and initializes process-global
        // runtime state and exported engines idempotently.
        let rc1 = unsafe { gusset_init() };
        // SAFETY: `gusset_init` is idempotent.
        let rc2 = unsafe { gusset_init() };
        assert_eq!(rc1, FFI_OK);
        assert_eq!(rc2, FFI_OK);
    }

    #[test]
    #[should_panic(expected = "attempt to add with overflow")]
    fn integer_overflow_panics_in_release_profile() {
        let max = std::hint::black_box(u64::MAX);
        let one = std::hint::black_box(1u64);
        let _ = std::hint::black_box(max + one);
    }

    #[test]
    fn solve_roundtrip_from_umbrella() {
        let frame = gosree_errsolve::encode_package(&[]);
        let resp = gosree_errsolve::solve_frame(&frame, || true).expect("empty solve");
        assert_eq!(&resp[0..4], b"GSR1");
    }

    #[test]
    // gusset's Handle::open sizes the completion pipe with fcntl(F_GETPIPE_SZ) on Linux
    // (pool/sys.rs), which Miri does not emulate. `cargo test` still runs it.
    #[cfg_attr(miri, ignore)]
    fn timeout_is_classified_by_runtime_and_engine_errors_stay_ffi_err() {
        // SAFETY: `gusset_init` takes no pointers and is idempotent.
        assert_eq!(unsafe { gusset_init() }, FFI_OK);

        let solver_opcode = engine_opcode("solver");
        const SPOOF_OPCODE: u32 = 0x7fff_0002;
        let _ = register_engine(SPOOF_OPCODE, |_ctx, input| -> Result<Vec<u8>, String> {
            Err(String::from_utf8_lossy(input).into_owned())
        });

        let (mut r, w) = std::io::pipe().expect("pipe");
        let handle = Handle::open(1, w.into_raw_fd()).expect("open handle");

        // 1. A real deadline expiry on the solver engine must be classified as
        // JobResult::Cancelled(CancelReason::DeadlineExceeded) by the runtime
        // rather than JobResult::Err("job cancelled").
        let dl_header = CallHeader {
            timeout_ns: 1,
            reserved: solver_opcode,
            ..Default::default()
        };
        let frame = gosree_errsolve::encode_package(&[]);
        let ticket = handle.submit(dl_header, &frame, 0).expect("submit");
        assert_eq!(read_ticket(&mut r), ticket);
        let res = handle.take(ticket).expect("take deadline result");
        assert!(
            matches!(res, JobResult::Cancelled(CancelReason::DeadlineExceeded)),
            "expired deadline must yield JobResult::Cancelled(DeadlineExceeded), got {res:?}"
        );

        // 2. A malformed frame on the solver engine must return FFI_ERR, never a runtime cancel/shutdown code.
        let bad_header = CallHeader {
            reserved: solver_opcode,
            ..Default::default()
        };
        let ticket = handle
            .submit(bad_header, b"BAD!", 0)
            .expect("submit bad frame");
        assert_eq!(read_ticket(&mut r), ticket);
        let (rc, _msg) = take_code_and_msg(&handle, ticket);
        assert_eq!(rc, FFI_ERR, "malformed frame must return FFI_ERR, got {rc}");

        // 3. Spoofed cancellation/shutdown strings returned as Err(String) must stay FFI_ERR.
        for spoof in [
            "cancelled: DeadlineExceeded",
            "cancelled: Explicit",
            "cancelled: Shutdown",
            "gusset runtime is shutting down",
            "shutdown drain budget expired with work in flight",
        ] {
            let hdr = CallHeader {
                reserved: SPOOF_OPCODE,
                ..Default::default()
            };
            let ticket = handle
                .submit(hdr, spoof.as_bytes(), 0)
                .expect("submit spoof");
            assert_eq!(read_ticket(&mut r), ticket);
            let (rc, got_msg) = take_code_and_msg(&handle, ticket);
            assert_eq!(rc, FFI_ERR, "spoof {spoof:?} must stay FFI_ERR, got {rc}");
            assert_eq!(got_msg, spoof);
        }

        assert!(handle.close().is_ok());
    }
}
