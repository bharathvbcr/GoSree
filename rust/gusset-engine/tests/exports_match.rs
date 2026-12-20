//! R1: the GoSree C ABI surface in `libgusset.a` must match `internal/gusseterr/exports.txt`.
//!
//! Modeled on `gusset/tests/rust/exports_match.rs`: checks every present archive
//! (`debug/libgusset.a`, `release/libgusset.a`, `gusset/libgusset.a`), prefers the
//! Rust toolchain's `llvm-nm` (so fat-LTO archives are readable), and fails loudly
//! if no archive exists or if `nm` reports any unreadable member.

#![cfg(not(miri))]

use std::collections::BTreeSet;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

fn llvm_nm_path() -> Option<PathBuf> {
    let out = Command::new("rustc").arg("--print").arg("sysroot").output();
    let out = match out {
        Ok(o) if o.status.success() => o,
        _ => return None,
    };
    let sysroot = PathBuf::from(String::from_utf8_lossy(&out.stdout).trim().to_string());

    let rustlib = sysroot.join("lib/rustlib");
    let entries = match fs::read_dir(&rustlib) {
        Ok(e) => e,
        Err(_) => return None,
    };
    for entry in entries.flatten() {
        let candidate = entry.path().join("bin/llvm-nm");
        if candidate.exists() {
            return Some(candidate);
        }
    }
    None
}

fn defined_gosree_symbols(nm: &Path, lib: &Path) -> Result<BTreeSet<String>, String> {
    let output = Command::new(nm)
        .arg("--defined-only")
        .arg(lib)
        .output()
        .map_err(|e| format!("failed to execute {nm:?}: {e}"))?;

    let stderr = String::from_utf8_lossy(&output.stderr);
    if !output.status.success() {
        return Err(format!("{nm:?} exited with {}: {stderr}", output.status));
    }
    if stderr.contains("error:") {
        return Err(format!(
            "{nm:?} could not read every member of {lib:?}; its symbol list is incomplete:\n{stderr}"
        ));
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let mut found = BTreeSet::new();
    for line in stdout.lines() {
        if line.contains(" T _gosree_") || line.contains(" T gosree_") {
            let parts: Vec<&str> = line.split_whitespace().collect();
            if let Some(sym) = parts.last() {
                let name = sym.trim_start_matches('_');
                if name.starts_with("gosree_") {
                    found.insert(name.to_string());
                }
            }
        }
    }
    Ok(found)
}

#[test]
fn test_exports_match_list() {
    let manifest_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let root_dir = manifest_dir.join("../..");

    let exports_path = root_dir.join("internal/gusseterr/exports.txt");
    let exports_txt = fs::read_to_string(&exports_path)
        .unwrap_or_else(|e| panic!("failed to read {exports_path:?}: {e}"));

    let expected_exports: BTreeSet<String> = exports_txt
        .lines()
        .map(|l| l.trim().to_string())
        .filter(|l| !l.is_empty() && !l.starts_with('#'))
        .collect();

    assert!(
        !expected_exports.is_empty(),
        "internal/gusseterr/exports.txt must list at least one exported C symbol"
    );

    let target_dir = match PathBuf::from(env!("CARGO_TARGET_TMPDIR")).parent() {
        Some(p) => p.to_path_buf(),
        None => root_dir.join("rust/target"),
    };
    let candidates: Vec<PathBuf> = [
        "debug/libgusset.a",
        "release/libgusset.a",
        "gusset/libgusset.a",
    ]
    .iter()
    .map(|p| target_dir.join(p))
    .filter(|p| p.exists())
    .collect();

    assert!(
        !candidates.is_empty(),
        "none of {target_dir:?}/{{debug,release,gusset}}/libgusset.a exists; \
         run `cargo build --manifest-path rust/Cargo.toml --locked --release && bash scripts/stage-gusset.sh` first"
    );

    let readers: Vec<PathBuf> = match llvm_nm_path() {
        Some(p) => vec![p, PathBuf::from("nm")],
        None => vec![PathBuf::from("nm")],
    };

    for lib_path in &candidates {
        let mut last_err = String::new();
        let mut checked = false;

        for nm in &readers {
            match defined_gosree_symbols(nm, lib_path) {
                Ok(found) => {
                    assert_eq!(
                        found, expected_exports,
                        "exported C ABI symbols in {lib_path:?} (read with {nm:?}) do not match \
                         internal/gusseterr/exports.txt"
                    );
                    checked = true;
                    break;
                }
                Err(e) => last_err = e,
            }
        }

        assert!(
            checked,
            "could not read the symbol table of {lib_path:?}. Install llvm-tools \
             (`rustup component add llvm-tools`) so archives can be read.\n\
             Last reader error: {last_err}"
        );
    }
}
