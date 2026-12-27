package gusseterr

// The script runs gen.go for this machine. `go generate` alone would build it for the target GOOS
// and GOARCH, which it exports.
//go:generate bash ../../scripts/stage-gusset.sh

// This tracked file declares nothing. gen.go, which scripts/stage-gusset.sh runs, writes the
// SHA-256 of the staged rust/target/gusset/libgusset.a into zz_archive_hash.go beside it. Go does
// not track the contents of a library named by -lgusset, so without that file a rebuild after the
// archive changed could keep the old Rust code. zz_archive_hash.go is gitignored: its value
// describes one machine's build.
