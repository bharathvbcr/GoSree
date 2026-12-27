package syncproto

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// TestNonCopyableMatchesOverrides keeps SYNC002's type list and the override table together: a sync
// or sync/atomic type that is shareable by pointer must not be copied, and the other way round.
func TestNonCopyableMatchesOverrides(t *testing.T) {
	want := map[string]bool{}
	for _, o := range kinds.Overrides() {
		if o.Pointer && (strings.HasPrefix(o.Name, "sync.") || strings.HasPrefix(o.Name, "sync/atomic.")) {
			want[o.Name] = true
			if !nonCopyableSyncTypes[o.Name] {
				t.Errorf("%s is a pointer override but SYNC002 allows copying it", o.Name)
			}
		}
	}
	for name := range nonCopyableSyncTypes {
		if !want[name] {
			t.Errorf("SYNC002 lists %s, which is not a pointer override", name)
		}
	}
}
