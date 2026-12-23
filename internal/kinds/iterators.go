package kinds

import "sort"

// syncIterators lists standard library iterator constructors (by types.Func.FullName) whose
// returned iter.Seq / iter.Seq2 is verified to invoke its yield callback synchronously without
// retaining it or spawning a goroutine.
//
// Every entry is checked against the active Go toolchain by checkCallTables (TestCallTablesResolve)
// and counts against overrideBudget (TestOverrideBudget).
//
// iter.Pull and iter.Pull2 are deliberately excluded because coroutine lifetimes can outlive a
// single synchronous loop frame.
var syncIterators = map[string]bool{
	// slices
	"slices.All":      true,
	"slices.Backward": true,
	"slices.Chunk":    true,
	"slices.Values":   true,
	// maps
	"maps.All":    true,
	"maps.Keys":   true,
	"maps.Values": true,
	// strings
	"strings.FieldsFuncSeq": true,
	"strings.FieldsSeq":     true,
	"strings.Lines":         true,
	"strings.SplitAfterSeq": true,
	"strings.SplitSeq":      true,
	// bytes
	"bytes.FieldsFuncSeq": true,
	"bytes.FieldsSeq":     true,
	"bytes.Lines":         true,
	"bytes.SplitAfterSeq": true,
	"bytes.SplitSeq":      true,
}

// SyncIterators returns every FullName in the verified synchronous stdlib iterator table, sorted.
func SyncIterators() []string {
	out := make([]string, 0, len(syncIterators))
	for name := range syncIterators {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// IsSyncIterator reports whether fullName is a verified synchronous, non-escaping stdlib iterator
// constructor.
func IsSyncIterator(fullName string) bool {
	return syncIterators[fullName]
}
