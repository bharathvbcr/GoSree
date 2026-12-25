//go:generate go run -buildvcs=false gen.go

package gusseterr

// This file is a tracked stub, and nothing rewrites it.
//
// `go generate ./internal/gusseterr` (gen.go) stages rust/target/release/libgusset.a
// into rust/target/gusset/libgusset.a via gussetseal -strip-lto and writes the
// SHA-256 of the verified staged archive into zz_archive_hash.go beside this file.
// zz_archive_hash.go is gitignored because its value describes one machine's
// build output; its only job is to invalidate the Go build cache so Go recompiles
// and relinks this package whenever libgusset.a changes.
