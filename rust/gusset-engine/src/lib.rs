//! Gusset umbrella staticlib (`libgusset.a`) for GoSree (`gosree`).
//!
//! Per Gusset R14, a Go binary links exactly one Rust staticlib (`libgusset.a`),
//! which owns the `Counting<System>` global allocator, installs the global
//! error-discipline CFG solver on opcode 0 (`set_engine_handler`), and registers
//! the intentional panic self-test opcode (`OPCODE_SELF_TEST_PANIC`) so Go can
//! prove the `catch_unwind` panic firewall against this archive.

// Gusset R2: Enforce panic = "unwind" at compile time inside the umbrella crate.
// Cargo omits profile-level panic overrides (e.g. CARGO_PROFILE_RELEASE_PANIC=abort)
// from CARGO_CFG_PANIC in build.rs, and GoSree may pin an older Gusset commit.
#[cfg(not(panic = "unwind"))]
compile_error!(
    "gosree-gusset-engine requires panic = 'unwind'; building without stack unwinding disables the Gusset panic firewall (R2)."
);

use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::OnceLock;

use gusset_core::ffi::guard::drop_panic_payload;
use gusset_core::{register_engine, set_engine_handler, Counting, JobContext};

/// Tracks every Rust heap allocation in the host Go process so `gusset.Stats()`
/// and `gusset.AdviseMemoryLimit()` reflect actual Rust memory usage.
#[global_allocator]
static ALLOCATOR: Counting<std::alloc::System> = Counting::new(std::alloc::System);

/// Intentional panic opcode used exclusively by `gusseterr.SelfTest` on a
/// throwaway `gusset.Handle` to verify `ErrPanic` -> `ErrPoisoned` -> clean
/// handle recovery.
pub const OPCODE_SELF_TEST_PANIC: u32 = 0x7fff_0001;

static INIT_STATUS: OnceLock<i32> = OnceLock::new();

fn run_init_guarded<F>(f: F) -> i32
where
    F: FnOnce() -> i32,
{
    match catch_unwind(AssertUnwindSafe(f)) {
        Ok(rc) => rc,
        Err(payload) => {
            drop_panic_payload(payload);
            -1
        }
    }
}

/// Installs the GoSree error-discipline solver on Gusset's global handler
/// (opcode 0) and registers `OPCODE_SELF_TEST_PANIC`.
///
/// Idempotent: safe if invoked more than once in the same process.
/// Returns `0` when all opcodes registered cleanly, `-1` if initialization
/// panicked across the firewall, or the positive count of failed registrations
/// otherwise.
///
/// # Safety
///
/// Called from Go via cgo (`#cgo noescape`, `#cgo nocallback`) before the first
/// `gusset.Open` submission.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gosree_gusset_init() -> i32 {
    run_init_guarded(|| {
        #[cfg(test)]
        fault::trip();
        init_engines()
    })
}

fn init_engines() -> i32 {
    *INIT_STATUS.get_or_init(|| {
        set_engine_handler(
            |ctx: &JobContext, input: &[u8]| -> Result<Vec<u8>, String> {
                ctx.check().map_err(|_| "job cancelled".to_string())?;
                gosree_errsolve::solve_frame(input, || ctx.check().is_ok())
                    .map_err(|err| err.wire_message())
            },
        );

        let results = [register_engine(
            OPCODE_SELF_TEST_PANIC,
            |_: &JobContext, _: &[u8]| -> Result<Vec<u8>, String> {
                panic!("gosree gusset self-test panic");
            },
        )];
        results.iter().filter(|r| r.is_err()).count() as i32
    })
}

#[cfg(test)]
mod fault {
    use std::sync::Mutex;
    use std::thread::{self, ThreadId};

    #[derive(Clone, Copy)]
    pub(super) enum Kind {
        Message,
        PanickingDrop,
    }

    static ARMED: Mutex<Vec<(ThreadId, Kind)>> = Mutex::new(Vec::new());

    pub(super) fn arm(kind: Kind) {
        let me = thread::current().id();
        let mut slots = ARMED.lock().unwrap_or_else(|e| e.into_inner());
        if let Some((_, existing)) = slots.iter_mut().find(|(id, _)| *id == me) {
            *existing = kind;
        } else {
            slots.push((me, kind));
        }
    }

    pub(super) fn trip() {
        let me = thread::current().id();
        let kind = {
            let mut slots = ARMED.lock().unwrap_or_else(|e| e.into_inner());
            slots
                .iter()
                .position(|(id, _)| *id == me)
                .map(|idx| slots.swap_remove(idx).1)
        };
        match kind {
            Some(Kind::Message) => panic!("injected gosree_gusset_init panic"),
            Some(Kind::PanickingDrop) => {
                struct DropBomb;
                impl Drop for DropBomb {
                    fn drop(&mut self) {
                        panic!("injected gosree_gusset_init destructor panic");
                    }
                }
                std::panic::panic_any(DropBomb);
            }
            None => {}
        }
    }
}

#[cfg(test)]
#[allow(clippy::disallowed_methods)]
mod tests {
    use super::*;
    use gusset_core::ffi::{gusset_status_free, gusset_take};
    use gusset_core::pool::JobResult;
    use gusset_core::{CallHeader, CancelReason, FfiStatus, Handle, FFI_ERR};
    use std::io::Read;
    use std::os::fd::IntoRawFd;
    use std::sync::Arc;

    fn read_ticket(r: &mut std::io::PipeReader) -> u64 {
        let mut buf = [0u8; 8];
        r.read_exact(&mut buf)
            .unwrap_or_else(|e| panic!("read completion ticket: {e:?}"));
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
    fn init_is_idempotent_and_succeeds() {
        // SAFETY: `gosree_gusset_init` takes no pointers and initializes process-global
        // handlers via `OnceLock`, so calling it directly in a unit test is sound.
        let rc1 = unsafe { gosree_gusset_init() };
        // SAFETY: `gosree_gusset_init` is idempotent and returns the cached `OnceLock` status.
        let rc2 = unsafe { gosree_gusset_init() };
        assert_eq!(rc1, 0);
        assert_eq!(rc2, 0);
    }

    #[test]
    fn init_catches_panic_and_returns_minus_one() {
        fault::arm(fault::Kind::Message);
        // SAFETY: `gosree_gusset_init` takes no pointers and guards unwinding via `catch_unwind`.
        let rc = unsafe { gosree_gusset_init() };
        assert_eq!(rc, -1);
    }

    #[test]
    fn init_catches_panicking_destructor_payload_and_returns_minus_one() {
        fault::arm(fault::Kind::PanickingDrop);
        // SAFETY: `gosree_gusset_init` takes no pointers and disposes panicking payloads safely.
        let rc = unsafe { gosree_gusset_init() };
        assert_eq!(rc, -1);
    }

    #[test]
    fn init_fault_injection_is_isolated_per_thread() {
        let barrier = Arc::new(std::sync::Barrier::new(2));
        let b1 = Arc::clone(&barrier);
        let t1 = std::thread::spawn(move || {
            fault::arm(fault::Kind::Message);
            b1.wait();
            // SAFETY: `gosree_gusset_init` takes no pointers and guards unwinding via `catch_unwind`.
            unsafe { gosree_gusset_init() }
        });
        let b2 = Arc::clone(&barrier);
        let t2 = std::thread::spawn(move || {
            fault::arm(fault::Kind::PanickingDrop);
            b2.wait();
            // SAFETY: `gosree_gusset_init` takes no pointers and disposes panicking payloads safely.
            unsafe { gosree_gusset_init() }
        });
        assert_eq!(
            t1.join().unwrap_or_else(|e| panic!("t1 panicked: {e:?}")),
            -1
        );
        assert_eq!(
            t2.join().unwrap_or_else(|e| panic!("t2 panicked: {e:?}")),
            -1
        );
    }

    #[test]
    #[should_panic(expected = "attempt to add with overflow")]
    fn integer_overflow_panics_in_release_profile() {
        let max = std::hint::black_box(u64::MAX);
        let one = std::hint::black_box(1u64);
        let _ = std::hint::black_box(max + one);
    }

    #[test]
    fn run_init_guarded_returns_minus_one_on_panic() {
        assert_eq!(run_init_guarded(|| 0), 0);
        assert_eq!(run_init_guarded(|| 2), 2);
        assert_eq!(
            run_init_guarded(|| -> i32 { panic!("simulated gosree_gusset_init panic") }),
            -1
        );
    }

    #[test]
    fn solve_roundtrip_from_umbrella() {
        let frame = gosree_errsolve::encode_package(&[]);
        let resp = gosree_errsolve::solve_frame(&frame, || true)
            .unwrap_or_else(|e| panic!("empty solve: {e:?}"));
        assert_eq!(&resp[0..4], b"GSR1");
    }

    #[test]
    // gusset's Handle::open sizes the completion pipe with fcntl(F_GETPIPE_SZ) on Linux
    // (pool/sys.rs), which Miri does not emulate. `cargo test` still runs it.
    #[cfg_attr(miri, ignore)]
    fn timeout_is_classified_by_runtime_and_engine_errors_stay_ffi_err() {
        // SAFETY: `gosree_gusset_init` takes no pointers and is idempotent (`OnceLock`).
        assert_eq!(unsafe { gosree_gusset_init() }, 0);

        const SPOOF_OPCODE: u32 = 0x7fff_0002;
        let _ = register_engine(SPOOF_OPCODE, |_ctx, input| -> Result<Vec<u8>, String> {
            Err(String::from_utf8_lossy(input).into_owned())
        });

        let (mut r, w) = std::io::pipe().unwrap_or_else(|e| panic!("pipe: {e:?}"));
        let handle =
            Handle::open(1, w.into_raw_fd()).unwrap_or_else(|e| panic!("open handle: {e:?}"));

        // 1. A real deadline expiry on opcode 0 must be classified as
        // JobResult::Cancelled(CancelReason::DeadlineExceeded) by the runtime
        // rather than JobResult::Err("job cancelled").
        let dl_header = CallHeader {
            timeout_ns: 1,
            ..Default::default()
        };
        let frame = gosree_errsolve::encode_package(&[]);
        let ticket = handle
            .submit(dl_header, &frame, 0)
            .unwrap_or_else(|e| panic!("submit: {e:?}"));
        assert_eq!(read_ticket(&mut r), ticket);
        let res = handle
            .take(ticket)
            .unwrap_or_else(|e| panic!("take deadline result: {e:?}"));
        assert!(
            matches!(res, JobResult::Cancelled(CancelReason::DeadlineExceeded)),
            "expired deadline must yield JobResult::Cancelled(DeadlineExceeded), got {res:?}"
        );

        // 2. A malformed frame on opcode 0 must return FFI_ERR, never a runtime cancel/shutdown code.
        let ticket = handle
            .submit(CallHeader::default(), b"BAD!", 0)
            .unwrap_or_else(|e| panic!("submit bad frame: {e:?}"));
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
                .unwrap_or_else(|e| panic!("submit spoof: {e:?}"));
            assert_eq!(read_ticket(&mut r), ticket);
            let (rc, got_msg) = take_code_and_msg(&handle, ticket);
            assert_eq!(rc, FFI_ERR, "spoof {spoof:?} must stay FFI_ERR, got {rc}");
            assert_eq!(got_msg, spoof);
        }

        assert!(handle.close().is_ok());
    }
}
