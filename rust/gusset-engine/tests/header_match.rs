//! R1/I6: the C declarations in `internal/gusseterr/engine_unix.go`'s cgo preamble
//! must agree with the `extern "C"` exports in `rust/gusset-engine/src/lib.rs`,
//! signature by signature, and with `internal/gusseterr/exports.txt`.

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;

#[derive(Debug, PartialEq, Eq)]
struct Signature {
    ret: String,
    params: Vec<String>,
}

fn read_repo_file(rel: &str) -> String {
    let path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../..")
        .join(rel);
    fs::read_to_string(&path).unwrap_or_else(|e| panic!("failed to read {path:?}: {e}"))
}

fn rust_type_to_c(t: &str) -> String {
    let mut rest = t.trim();
    let mut stars = 0usize;
    let mut is_const = false;

    loop {
        if let Some(r) = rest.strip_prefix("*mut") {
            stars += 1;
            rest = r.trim_start();
        } else if let Some(r) = rest.strip_prefix("*const") {
            stars += 1;
            is_const = true;
            rest = r.trim_start();
        } else {
            break;
        }
    }

    let base = match rest {
        "i32" => "int32_t",
        "u32" => "uint32_t",
        "i64" => "int64_t",
        "u64" => "uint64_t",
        "u8" => "uint8_t",
        "usize" => "size_t",
        "()" | "" => "void",
        other => other,
    };

    let mut out = String::new();
    if is_const {
        out.push_str("const");
    }
    out.push_str(base);
    for _ in 0..stars {
        out.push('*');
    }
    out
}

fn normalise_c_type(t: &str) -> String {
    t.chars().filter(|c| !c.is_whitespace()).collect()
}

fn c_param_type(decl: &str) -> String {
    let decl = decl.trim();
    match decl.rfind(|c: char| !(c.is_alphanumeric() || c == '_')) {
        Some(split) => {
            let (ty, name) = decl.split_at(split + 1);
            if name.is_empty() || ty.trim().is_empty() {
                normalise_c_type(decl)
            } else {
                normalise_c_type(ty)
            }
        }
        None => normalise_c_type(decl),
    }
}

/// Extracts the `/* ... */` cgo preamble immediately preceding `import "C"`.
fn extract_cgo_preamble(go_src: &str) -> &str {
    let import_c = go_src
        .find("import \"C\"")
        .unwrap_or_else(|| panic!("internal/gusseterr/engine_unix.go has no `import \"C\"`"));
    let before = go_src[..import_c].trim_end();
    let end = before
        .rfind("*/")
        .unwrap_or_else(|| panic!("no `/* ... */` cgo preamble found before `import \"C\"`"));
    let start = before[..end]
        .rfind("/*")
        .unwrap_or_else(|| panic!("unterminated cgo preamble comment"));
    &before[start + 2..end]
}

fn parse_cgo_declarations(preamble: &str) -> BTreeMap<String, Signature> {
    let mut out = BTreeMap::new();

    for line in preamble.lines() {
        let line = line.trim();
        if !line.ends_with(");")
            || !line.contains("gosree_")
            || line.starts_with("//")
            || line.starts_with('#')
        {
            continue;
        }

        let Some(open) = line.find('(') else {
            continue;
        };
        let Some(close) = line.rfind(')') else {
            continue;
        };

        let head = &line[..open];
        let name_start = match head.rfind(|c: char| !(c.is_alphanumeric() || c == '_')) {
            Some(i) => i + 1,
            None => 0,
        };
        let name = head[name_start..].trim().to_string();
        let ret = normalise_c_type(&head[..name_start]);

        let inner = &line[open + 1..close];
        let params: Vec<String> = if inner.trim() == "void" || inner.trim().is_empty() {
            Vec::new()
        } else {
            inner.split(',').map(c_param_type).collect()
        };

        out.insert(name, Signature { ret, params });
    }

    out
}

fn parse_rust(src: &str) -> BTreeMap<String, Signature> {
    let mut out = BTreeMap::new();

    for marker in ["pub unsafe extern \"C\" fn ", "pub extern \"C\" fn "] {
        let mut cursor = 0usize;
        while let Some(found) = src[cursor..].find(marker) {
            let start = cursor + found + marker.len();
            let Some(rel_open) = src[start..].find('(') else {
                break;
            };
            let open = start + rel_open;
            let name = src[start..open].trim().to_string();

            let mut depth = 0usize;
            let mut close = None;
            for (i, ch) in src[open..].char_indices() {
                match ch {
                    '(' => depth += 1,
                    ')' => {
                        depth -= 1;
                        if depth == 0 {
                            close = Some(open + i);
                            break;
                        }
                    }
                    _ => {}
                }
            }
            let close = close.unwrap_or_else(|| panic!("unterminated parameter list for {name}"));

            let params: Vec<String> = src[open + 1..close]
                .split(',')
                .map(str::trim)
                .filter(|p| !p.is_empty())
                .map(|p| match p.split_once(':') {
                    Some((_, ty)) => rust_type_to_c(ty),
                    None => panic!("parameter `{p}` of {name} has no type"),
                })
                .collect();

            let tail = &src[close + 1..];
            let body = tail
                .find('{')
                .unwrap_or_else(|| panic!("no body found for {name}"));
            let ret = match tail[..body].trim().strip_prefix("->") {
                Some(r) => rust_type_to_c(r),
                None => "void".to_string(),
            };

            out.insert(name, Signature { ret, params });
            cursor = close;
        }
    }

    out
}

#[test]
fn cgo_preamble_declarations_match_rust_exports() {
    let rust = parse_rust(&read_repo_file("rust/gusset-engine/src/lib.rs"));
    let go_src = read_repo_file("internal/gusseterr/engine_unix.go");
    let preamble = extract_cgo_preamble(&go_src);

    assert!(
        preamble.lines().any(|l| l.trim() == "#include <stdint.h>"),
        "internal/gusseterr/engine_unix.go cgo preamble must `#include <stdint.h>` for fixed-width C ABI types"
    );

    let header = parse_cgo_declarations(preamble);

    assert!(
        !rust.is_empty(),
        "parsed zero extern \"C\" exports from rust/gusset-engine/src/lib.rs"
    );

    let rust_names: Vec<&String> = rust.keys().collect();
    let header_names: Vec<&String> = header.keys().collect();
    assert_eq!(
        rust_names, header_names,
        "engine_unix.go declares a different set of functions than rust/gusset-engine exports"
    );

    for (name, rust_sig) in &rust {
        let header_sig = header.get(name).unwrap_or_else(|| {
            panic!("{name} is exported from Rust but not declared in engine_unix.go")
        });
        assert_eq!(
            rust_sig.ret, header_sig.ret,
            "{name}: Rust returns `{}`, engine_unix.go declares `{}`",
            rust_sig.ret, header_sig.ret
        );
        assert_eq!(
            rust_sig.params.len(),
            header_sig.params.len(),
            "{name}: Rust takes {} parameters, engine_unix.go declares {}",
            rust_sig.params.len(),
            header_sig.params.len()
        );
        for (i, (r, h)) in rust_sig
            .params
            .iter()
            .zip(header_sig.params.iter())
            .enumerate()
        {
            assert_eq!(
                r, h,
                "{name} parameter {i}: Rust has `{r}`, engine_unix.go declares `{h}`"
            );
        }
    }
}

#[test]
fn exports_list_matches_cgo_preamble_and_rust_source() {
    let listed: Vec<String> = read_repo_file("internal/gusseterr/exports.txt")
        .lines()
        .map(str::trim)
        .filter(|l| !l.is_empty() && !l.starts_with('#'))
        .map(str::to_string)
        .collect();

    let mut sorted = listed.clone();
    sorted.sort();
    assert_eq!(
        listed, sorted,
        "internal/gusseterr/exports.txt must stay sorted"
    );

    let rust: Vec<String> = parse_rust(&read_repo_file("rust/gusset-engine/src/lib.rs"))
        .into_keys()
        .collect();
    let go_src = read_repo_file("internal/gusseterr/engine_unix.go");
    let header: Vec<String> = parse_cgo_declarations(extract_cgo_preamble(&go_src))
        .into_keys()
        .collect();

    assert_eq!(
        listed, rust,
        "exports.txt disagrees with the `extern \"C\"` functions in rust/gusset-engine/src/lib.rs"
    );
    assert_eq!(
        listed, header,
        "exports.txt disagrees with the C declarations in internal/gusseterr/engine_unix.go"
    );
}
