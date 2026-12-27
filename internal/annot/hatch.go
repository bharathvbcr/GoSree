package annot

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"
	"unicode"
)

// validHatchRules lists every normalized GoSree diagnostic rule code that a //gosree:unsafe(...)
// hatch may suppress. SAFE007 (malformed/stale directive) cannot be suppressed.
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
	"SAFE011":   true,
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
	"SYNC004":   true,
}

// normalizeRule canonicalizes a rule or diagnostic category (e.g. "SAFE003-forkjoin" -> "SAFE003").
func normalizeRule(rule string) string {
	rule = strings.TrimSpace(rule)
	if base, _, ok := strings.Cut(rule, "-"); ok {
		rule = base
	}
	return strings.ToUpper(rule)
}

// A hatch is one //gosree:unsafe(RULE,...) scope. It covers the positions in [start, end) that are
// in none of its holes, and only for the normalized rule codes in ruleSet. Which code that is
// follows one rule a reader can apply by eye:
//
// A hatch covers the code written under it: on its own line above a statement, or in a declaration's
// doc comment, it covers that whole statement or declaration (doc comment included); written on the
// same line as code, it covers that line's statement except the bodies of blocks in it that span
// several lines.
type hatch struct {
	start, end token.Pos
	// holes are disjoint and in source order.
	holes []span
	// at and atEnd delimit the directive comment, where a stale hatch is reported.
	at, atEnd token.Pos
	// rules are the normalized rule codes this hatch suppresses, in source order.
	rules   []string
	ruleSet map[string]bool
}

// Hatch is a //gosree:unsafe directive: Pos and End delimit its comment.
// Rule is non-empty when only a specific rule entry inside a multi-rule hatch is stale,
// or empty when the entire hatch muted nothing.
type Hatch struct {
	Pos, End token.Pos
	Rule     string
}

func (h *hatch) covers(pos token.Pos, rule string) bool {
	if !h.ruleSet[rule] {
		return false
	}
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

// overlappingRule returns the first rule (in o's source order) that both h and o suppress, or "".
func (h *hatch) overlappingRule(o *hatch) string {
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
	h := &hatch{start: target.Pos(), end: target.End(), at: c.Pos(), atEnd: c.End(), rules: rules, ruleSet: ruleSet}
	if doc := docOf(target); doc != nil && doc == cg {
		// A declaration's doc comment is part of the declaration: it holds //go:linkname and the
		// like, which the hatch on the declaration is about.
		h.start = cg.Pos()
	}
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

// parseHatchRules splits the text after //gosree:unsafe into its normalized rule codes. problem says
// what is wrong with a malformed one, and is empty otherwise.
func parseHatchRules(args string, hasRuleParen bool) (rules []string, problem string) {
	if !hasRuleParen {
		return nil, "requires explicit rule tag(s), e.g. //gosree:unsafe(SAFE001) <reason>"
	}
	closeIdx := strings.IndexByte(args, ')')
	if closeIdx < 0 {
		return nil, "has unclosed rule list: write //gosree:unsafe(RULE) <reason>"
	}
	rawRules := args[1:closeIdx]
	rest := args[closeIdx+1:]
	if rest != "" && strings.IndexFunc(rest, unicode.IsSpace) != 0 {
		return nil, "needs white space between rule list and reason"
	}
	if strings.TrimSpace(rawRules) == "" {
		return nil, "requires at least one rule name inside ()"
	}
	seen := map[string]bool{}
	for part := range strings.SplitSeq(rawRules, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return nil, fmt.Sprintf("has an empty rule entry in (%s)", rawRules)
		}
		norm := strings.ToUpper(tok)
		if !validHatchRules[norm] {
			return nil, fmt.Sprintf("names unknown rule %q", tok)
		}
		if seen[norm] {
			return nil, "repeats rule " + norm
		}
		seen[norm] = true
		rules = append(rules, norm)
	}
	reason := strings.TrimSpace(rest)
	if reason == "" {
		return nil, "needs a reason after the directive"
	}
	if !visibleReason(reason) {
		return nil, fmt.Sprintf("needs a reason after the directive: %q has no visible letter or digit", reason)
	}
	return rules, ""
}

// UnsafeMatcherFromAST returns a predicate reporting whether a position lies in a well-formed
// //gosree:unsafe scope of file that lists rule. It needs no type information, so it serves files
// the build excludes.
func UnsafeMatcherFromAST(fset *token.FileSet, file *ast.File) func(token.Pos, string) bool {
	var hatches []*hatch
	starts, ends, _, _ := lineStarts(fset, file)
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			_, verb, args, hasRuleParen, ok := parseDirective(c.Text)
			if !ok || verb != "unsafe" {
				continue
			}
			rules, problem := parseHatchRules(args, hasRuleParen)
			target, inline := attach(fset, cg, c, starts, ends)
			if problem != "" || target == nil {
				continue
			}
			if h, ok := newHatch(fset, target, cg, c, inline, rules); ok {
				hatches = append(hatches, h)
			}
		}
	}
	return func(pos token.Pos, rule string) bool {
		norm := normalizeRule(rule)
		return slices.ContainsFunc(hatches, func(h *hatch) bool { return h.covers(pos, norm) })
	}
}
