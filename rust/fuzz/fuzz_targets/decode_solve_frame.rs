#![no_main]

use gosree_errsolve::{
    decode_package, solve_frame, MAX_BLOCKS, MAX_FUNCS, MAX_SLOTS, MAX_STATE_CELLS_PER_FUNC,
    RESP_MAGIC,
};
use libfuzzer_sys::fuzz_target;

/// Cap per-function state cells solved under ASan to avoid sanitizer OOM noise on synthetic
/// frames that approach the 896 MiB raw state ceiling; `decode_package` still validates every
/// frame against the full solver limits (`MAX_FUNCS`, `MAX_BLOCKS`, `MAX_SLOTS`,
/// `MAX_STATE_CELLS_PER_FUNC`).
const FUZZ_MAX_STATE_CELLS: u64 = 262_144;

fuzz_target!(|data: &[u8]| {
    match decode_package(data) {
        Err(_) => {
            // Any frame rejected by decode_package must also be rejected by solve_frame
            // without panicking.
            assert!(
                solve_frame(data, || false).is_err(),
                "solve_frame accepted a frame rejected by decode_package"
            );
        }
        Ok(funcs) => {
            assert!(funcs.len() <= MAX_FUNCS);
            let mut within_fuzz_budget = true;
            for func in &funcs {
                assert!(func.blocks.len() <= MAX_BLOCKS);
                assert!(func.slot_flags.len() <= MAX_SLOTS);
                let cells = (func.blocks.len() as u64).saturating_mul(func.slot_flags.len() as u64);
                assert!(cells <= MAX_STATE_CELLS_PER_FUNC);
                if cells > FUZZ_MAX_STATE_CELLS {
                    within_fuzz_budget = false;
                }
            }
            if !within_fuzz_budget {
                return;
            }
            if let Ok(resp) = solve_frame(data, || false) {
                assert!(resp.len() >= 12, "GSR1 response shorter than header");
                assert_eq!(&resp[..4], &RESP_MAGIC, "GSR1 response magic mismatch");
            }
        }
    }
});
