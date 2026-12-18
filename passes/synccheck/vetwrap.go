package synccheck

import (
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/copylock"
	"golang.org/x/tools/go/analysis/passes/lostcancel"
)

// runWrappedVet executes x/tools copylock and lostcancel analyzers, rewriting their diagnostics
// to GoSree rule IDs and routing them through annot.Index.Mute.
func (st *state) runWrappedVet() error {
	wrapped := []struct {
		analyzer *analysis.Analyzer
		category string
	}{
		{copylock.Analyzer, CopyLock},
		{lostcancel.Analyzer, LostCancel},
	}

	for _, w := range wrapped {
		sub := *st.pass
		cat := w.category
		sub.Report = func(d analysis.Diagnostic) {
			if !d.Pos.IsValid() {
				return
			}
			st.report(d.Pos, d.End, cat, d.Message, d.Related...)
		}
		if _, err := w.analyzer.Run(&sub); err != nil {
			return err
		}
	}
	return nil
}
