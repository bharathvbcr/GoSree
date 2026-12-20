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
#[no_mangle]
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
                ctx.check()
                    .map_err(|reason| format!("cancelled: {reason:?}"))?;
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

    static ARMED: Mutex<Option<(ThreadId, Kind)>> = Mutex::new(None);

    pub(super) fn arm(kind: Kind) {
        let mut slot = ARMED.lock().unwrap_or_else(|e| e.into_inner());
        *slot = Some((thread::current().id(), kind));
    }

    pub(super) fn trip() {
        let me = thread::current().id();
        let kind = {
            let mut slot = ARMED.lock().unwrap_or_else(|e| e.into_inner());
            match *slot {
                Some((id, k)) if id == me => {
                    *slot = None;
                    Some(k)
                }
                _ => None,
            }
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
mod tests {
    use super::*;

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
        let resp = gosree_errsolve::solve_frame(&frame, || true).expect("empty solve");
        assert_eq!(&resp[0..4], b"GSR1");
    }
}
