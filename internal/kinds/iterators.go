package kinds

import "sort"

// SyncIterator pairs a verified synchronous stdlib iterator constructor FullName with the Go
// release that introduced it.
type SyncIterator struct {
	Name  string
	MinGo string
}

// syncIterators lists standard library iterator constructors (by types.Func.FullName) whose
// returned iter.Seq / iter.Seq2 is verified to invoke its yield callback synchronously without
// retaining it or spawning a goroutine, mapped to the Go release that introduced each symbol.
//
// Every entry is checked against the active Go toolchain by checkCallTables (TestCallTablesResolve)
// and counts against overrideBudget (TestOverrideBudget).
//
// iter.Pull and iter.Pull2 are deliberately excluded because coroutine lifetimes can outlive a
// single synchronous loop frame.
var syncIterators = map[string]string{
	// slices
	"slices.All":      "go1.23",
	"slices.Backward": "go1.23",
	"slices.Chunk":    "go1.23",
	"slices.Values":   "go1.23",
	// maps
	"maps.All":    "go1.23",
	"maps.Keys":   "go1.23",
	"maps.Values": "go1.23",
	// strings
	"strings.FieldsFuncSeq": "go1.24",
	"strings.FieldsSeq":     "go1.24",
	"strings.Lines":         "go1.24",
	"strings.SplitAfterSeq": "go1.24",
	"strings.SplitSeq":      "go1.24",
	// bytes
	"bytes.FieldsFuncSeq": "go1.24",
	"bytes.FieldsSeq":     "go1.24",
	"bytes.Lines":         "go1.24",
	"bytes.SplitAfterSeq": "go1.24",
	"bytes.SplitSeq":      "go1.24",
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

// SyncIteratorEntries returns every entry in the verified synchronous stdlib iterator table, sorted
// by Name, along with its Go version metadata.
func SyncIteratorEntries() []SyncIterator {
	out := make([]SyncIterator, 0, len(syncIterators))
	for name, minGo := range syncIterators {
		out = append(out, SyncIterator{Name: name, MinGo: minGo})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// IsSyncIterator reports whether fullName is a verified synchronous, non-escaping stdlib iterator
// constructor.
func IsSyncIterator(fullName string) bool {
	_, ok := syncIterators[fullName]
	return ok
}
