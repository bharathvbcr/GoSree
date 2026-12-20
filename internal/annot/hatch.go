package annot

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

// Witness tags supported inside //gosree:unsafe(...) directives.
const (
	WitnessTransfer   = "TRANSFER"
	WitnessSharedLoad = "SHARED_LOAD"
)

// validHatchRules lists every normalized GoSree diagnostic rule code that a local
// //gosree:unsafe(RULE,...) hatch may suppress. SAFE007 (malformed/stale directive) cannot be
// suppressed.
var validHatchRules = map[string]bool{
	"SAFE001":   true,
	"SAFE002":   true,
	"SAFE003":   true,
	"SAFE004":   true,
	"SAFE005":   true,
	"SAFE006":   true,
	"SAFE008":   true,
	"SAFE009":   true,
	"SAFE010":   true,
	"BORROW001": true,
	"BORROW002": true,
	"BORROW003": true,
	"BORROW004": true,
	"CAP003":    true,
	"ERR001":    true,
	"ERR002":    true,
	"ERR003":    true,
	"ERR004":    true,
	"ERR005":    true,
	"SYNC001":   true,
	"SYNC002":   true,
	"SYNC003":   true,
}

// validWitnessTags lists witness scope tags allowed inside //gosree:unsafe(...).
// Witness tags never match local rule queries (Index.Mute); they only match explicit
// transfer-witness or shared-load-witness queries in passes/ownership.
var validWitnessTags = map[string]bool{
	WitnessTransfer:   true,
	WitnessSharedLoad: true,
}

// normalizeRule canonicalizes a rule or diagnostic category (e.g. "SAFE003-forkjoin" -> "SAFE003").
func normalizeRule(rule string) string {
	rule = strings.TrimSpace(rule)
	if base, _, ok := strings.Cut(rule, "-"); ok {
		rule = base
	}
	return strings.ToUpper(rule)
}

// A hatch is one //gosree:unsafe(...) or //gosree:trust(...) scope. It covers the positions in
// [start, end) that are in none of its holes, and only for the normalized rule codes or witness
// kinds it declares. Which code that is follows one rule a reader can apply by eye:
//
// A hatch covers the code written under it: on its own line above a statement, or in a declaration's
// doc comment, it covers that whole statement or declaration (doc comment included); written on the
// same line as code, it covers that line's statement except the bodies of blocks in it that span
// several lines.
type hatch struct {
	start, end token.Pos
	// holes are disjoint and in source order.
	holes []span
	// transferHoles exclude nested FuncLit bodies for transfer witnesses so a witness on an outer
	// `go func() { ... }()` does not cover nested transfers inside the closure body.
	transferHoles []span
	// at and atEnd delimit the directive comment, where a stale hatch is reported.
	at, atEnd token.Pos
	// deletePos and deleteEnd delimit the span to remove when pruning the entire directive.
	deletePos, deleteEnd token.Pos
	// rulesPos and rulesEnd delimit the "(...)" token inside //gosree:unsafe(...) for partial pruning.
	rulesPos, rulesEnd token.Pos
	// rules are the normalized rule codes and/or witness tags this hatch declares, in source order.
	rules   []string
	ruleSet map[string]bool
	// isTrust is true for //gosree:trust(<binding>, <cap>) <reason> directives.
	isTrust      bool
	trustBinding string
	trustCap     string // "iso" or "imm"
}

// Hatch is a //gosree:unsafe(...) or //gosree:trust(...) directive: Pos and End delimit its comment.
// Rule is non-empty when only a specific rule/witness entry inside a multi-tag hatch is stale,
// or empty when the entire hatch muted nothing.
type Hatch struct {
	Pos, End       token.Pos
	Rule           string
	DeletePos      token.Pos
	DeleteEnd      token.Pos
	RulesPos       token.Pos
	RulesEnd       token.Pos
	RemainingRules []string
	IsTrust        bool
}

func (h *hatch) coversPos(pos token.Pos) bool {
	if pos < h.start || pos >= h.end {
		return false
	}
	for _, s := range h.holes {
		if pos >= s.start && pos < s.end {
			return false
		}
	}
	return true
}

func (h *hatch) covers(pos token.Pos, rule string) bool {
	if h.isTrust || !validHatchRules[rule] || !h.ruleSet[rule] {
		return false
	}
	return h.coversPos(pos)
}

func (h *hatch) coversTransfer(pos token.Pos, bindings []string) (string, bool) {
	if !h.coversPos(pos) {
		return "", false
	}
	for _, s := range h.transferHoles {
		if pos >= s.start && pos < s.end {
			return "", false
		}
	}
	if h.isTrust {
		if h.trustCap == "iso" && slices.Contains(bindings, h.trustBinding) {
			return WitnessTransfer, true
		}
		return "", false
	}
	if h.ruleSet[WitnessTransfer] {
		return WitnessTransfer, true
	}
	return "", false
}

func (h *hatch) coversSharedLoad(pos token.Pos, bindings []string) (string, bool) {
	if !h.coversPos(pos) {
		return "", false
	}
	if h.isTrust {
		if h.trustCap == "imm" && slices.Contains(bindings, h.trustBinding) {
			return WitnessSharedLoad, true
		}
		return "", false
	}
	if h.ruleSet[WitnessSharedLoad] {
		return WitnessSharedLoad, true
	}
	return "", false
}

func (h *hatch) size() token.Pos { return h.end - h.start }

// sameScope reports whether h and o cover exactly the same code.
func (h *hatch) sameScope(o *hatch) bool {
	if h.start != o.start || h.end != o.end || len(h.holes) != len(o.holes) {
		return false
	}
	for i := range h.holes {
		if h.holes[i] != o.holes[i] {
			return false
		}
	}
	return true
}

// overlappingRule returns the first rule/tag (in o's source order) that both h and o suppress, or "".
func (h *hatch) overlappingRule(o *hatch) string {
	if h.isTrust || o.isTrust {
		if h.isTrust && o.isTrust && h.trustBinding == o.trustBinding && h.trustCap == o.trustCap {
			return h.trustBinding + "," + h.trustCap
		}
		return ""
	}
	for _, r := range o.rules {
		if h.ruleSet[r] {
			return r
		}
	}
	return ""
}

// newHatch builds the hatch the directive c (in group cg) installs on target. inline is true when the
// directive shares a line with the code it is attached to. It returns ok=false when the hatch would
// cover nothing at all: a hatch on the line of an opening brace, which no reader can tell apart from a
// hatch on the block's first statement.
func newHatch(fset *token.FileSet, target ast.Node, cg *ast.CommentGroup, c *ast.Comment, inline bool, rules []string) (*hatch, bool) {
	ruleSet := make(map[string]bool, len(rules))
	for _, r := range rules {
		ruleSet[r] = true
	}
	h := &hatch{
		start:     target.Pos(),
		end:       target.End(),
		at:        c.Pos(),
		atEnd:     c.End(),
		deletePos: c.Pos(),
		deleteEnd: c.End(),
		rules:     rules,
		ruleSet:   ruleSet,
	}
	if doc := docOf(target); doc != nil && doc == cg {
		// A declaration's doc comment is part of the declaration: it holds //go:linkname and the
		// like, which the hatch on the declaration is about.
		h.start = cg.Pos()
	}
	// Record nested FuncLit bodies as transferHoles so a transfer witness on `go func() { ... }()`
	// covers the outer transfer root without covering nested transfers inside the closure body.
	ast.Inspect(target, func(n ast.Node) bool {
		if fl, ok := n.(*ast.FuncLit); ok && fl.Body != nil {
			h.transferHoles = append(h.transferHoles, span{fl.Body.Lbrace, fl.Body.End()})
			return false
		}
		return true
	})
	if !inline {
		return h, true
	}
	switch t := target.(type) {
	case *ast.BlockStmt:
		if multiLine(fset, t) {
			return nil, false
		}
	case *ast.CaseClause:
		// A clause the directive trails covers its case expressions, not the statements under it.
		if multiLine(fset, t) {
			h.holes = append(h.holes, span{t.Colon + 1, t.End()})
		}
		return h, true
	case *ast.CommClause:
		if multiLine(fset, t) {
			h.holes = append(h.holes, span{t.Colon + 1, t.End()})
		}
		return h, true
	}
	// Clauses live in a switch or select body, so the outermost multi-line blocks are all the holes.
	ast.Inspect(target, func(n ast.Node) bool {
		if b, ok := n.(*ast.BlockStmt); ok && multiLine(fset, b) {
			h.holes = append(h.holes, span{b.Lbrace, b.End()})
			return false
		}
		return true
	})
	return h, true
}

// multiLine reports whether n starts and ends on different physical lines.
func multiLine(fset *token.FileSet, n ast.Node) bool {
	return physLine(fset, n.Pos()) != physLine(fset, n.End())
}

// physLine is the line pos is on in the file as written. Every attachment decision uses it, never the
// //line-adjusted line: a //line directive must not move a directive onto other code.
func physLine(fset *token.FileSet, pos token.Pos) int {
	return fset.PositionFor(pos, false).Line
}

// docOf returns the doc comment of a declaration, spec or field, or nil.
func docOf(n ast.Node) *ast.CommentGroup {
	switch n := n.(type) {
	case *ast.FuncDecl:
		return n.Doc
	case *ast.GenDecl:
		return n.Doc
	case *ast.TypeSpec:
		return n.Doc
	case *ast.ValueSpec:
		return n.Doc
	case *ast.ImportSpec:
		return n.Doc
	case *ast.Field:
		return n.Doc
	}
	return nil
}
