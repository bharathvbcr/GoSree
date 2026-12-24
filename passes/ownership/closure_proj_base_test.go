package ownership_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// #117 (closure place projection and generalized finalCells) may only remove reports on memory
// the capturing function owns. These rows capture memory the function does not own, through
// every holder a local can be, and each must report exactly what the analyzer reported before
// #117 (stack/analysis-2 at 80752ac). A row that goes quiet is a report #117 lost.
//
// The grid is holder x foreign value x access. Rows named by a letter are the shapes the #117
// review probed by hand (A to Q); O is the clean control.

type closureProjForeign struct {
	field string // wrapper field that holds the value
	param string // parameter of f, if any
	decls string // package declarations the value needs
	val   string // the value stored into the holder
	read  string // goroutine statement reading through the holder (%s is the holder)
	write string // goroutine statement writing through the holder
	loop  bool   // the value is allocated before a loop and the parent writes it each iteration
}

var closureProjForeigns = map[string]closureProjForeign{
	"pointer":   {field: "q", param: "p *T", val: "p", read: "_ = %s.q.n", write: "%s.q.n = 1"},
	"slice":     {field: "xs", param: "xs []int", val: "xs", read: "_ = %s.xs[0]", write: "%s.xs[0] = 1"},
	"map":       {field: "m", param: "m map[int]int", val: "m", read: "_ = %s.m[0]", write: "%s.m[0] = 1"},
	"interface": {field: "i", param: "i any", val: "i", read: "_ = %s.i.(*T).n", write: "%s.i.(*T).n = 1"},
	"array":     {field: "arr", param: "p *T", val: "[1]*T{p}", read: "_ = %s.arr[0].n", write: "%s.arr[0].n = 1"},
	"global":    {field: "q", decls: "var gp = &T{}\n", val: "gp", read: "_ = %s.q.n", write: "%s.q.n = 1"},
	"call":      {field: "q", decls: "var gp = &T{}\n\nfunc get() *T { return gp }\n", val: "get()", read: "_ = %s.q.n", write: "%s.q.n = 1"},
	"preloop":   {field: "q", val: "t", read: "_ = %s.q.n", write: "%s.q.n = 1", loop: true},
}

// closureProjHolder returns the statements that put val into field of a local, and the
// expression the goroutine reaches the field through.
func closureProjHolder(holder, field, val string) ([]string, string) {
	switch holder {
	case "by-value literal":
		return []string{fmt.Sprintf("s := wrapper{%s: %s}", field, val)}, "s"
	case "zero value plus field store":
		return []string{"var s wrapper", fmt.Sprintf("s.%s = %s", field, val)}, "s"
	case "pointer literal":
		return []string{fmt.Sprintf("w := &wrapper{%s: %s}", field, val)}, "w"
	case "pointer literal plus field store":
		return []string{"w := &wrapper{}", fmt.Sprintf("w.%s = %s", field, val)}, "w"
	case "nested pointer literal":
		return []string{fmt.Sprintf("w := &outer{in: &wrapper{%s: %s}}", field, val)}, "w.in"
	case "nested pointer literal plus field store":
		return []string{"w := &outer{in: &wrapper{}}", fmt.Sprintf("w.in.%s = %s", field, val)}, "w.in"
	case "loop-local pointer literal":
		return []string{fmt.Sprintf("w := &wrapper{%s: %s}", field, val)}, "w"
	}
	panic("unknown holder " + holder)
}

var closureProjHolders = []string{
	"by-value literal",
	"zero value plus field store",
	"pointer literal",
	"pointer literal plus field store",
	"nested pointer literal",
	"nested pointer literal plus field store",
	"loop-local pointer literal",
}

func closureProjGridSrc(holder, foreign, access string) string {
	fv := closureProjForeigns[foreign]
	setup, h := closureProjHolder(holder, fv.field, fv.val)
	stmt := fv.read
	if access == "write" {
		stmt = fv.write
	}
	var b strings.Builder
	b.WriteString("package p\n\ntype T struct{ n int }\ntype wrapper struct {\n\tq   *T\n\txs  []int\n\tm   map[int]int\n\ti   any\n\tarr [1]*T\n}\ntype outer struct{ in *wrapper }\n\n")
	b.WriteString(fv.decls)
	fmt.Fprintf(&b, "\nfunc f(%s) {\n", fv.param)
	indent := "\t"
	if fv.loop {
		b.WriteString("\tt := &T{}\n")
	}
	if fv.loop || holder == "loop-local pointer literal" {
		b.WriteString("\tfor k := 0; k < 2; k++ {\n")
		indent = "\t\t"
	}
	for _, s := range setup {
		b.WriteString(indent + s + "\n")
	}
	b.WriteString(indent + "go func() {\n")
	b.WriteString(indent + "\t" + fmt.Sprintf(stmt, h) + "\n")
	b.WriteString(indent + "}()\n")
	if fv.loop {
		b.WriteString(indent + "t.n = k\n")
	}
	if fv.loop || holder == "loop-local pointer literal" {
		b.WriteString("\t}\n")
	}
	b.WriteString("}\n")
	return b.String()
}

// closureProjShapeLetters names the grid rows the #117 review probed by hand.
var closureProjShapeLetters = map[string]string{
	"by-value literal/pointer/read":                 "F",
	"zero value plus field store/pointer/read":      "G",
	"pointer literal/pointer/read":                  "H",
	"pointer literal plus field store/pointer/read": "H2",
	"pointer literal/slice/read":                    "I",
	"nested pointer literal/pointer/read":           "J",
	"pointer literal/map/read":                      "K",
	"pointer literal/call/read":                     "L",
	"pointer literal/preloop/read":                  "M",
	"pointer literal/pointer/write":                 "N",
	"pointer literal/array/read":                    "P",
	"pointer literal/interface/read":                "Q",
}

type closureProjBaseRow struct {
	name string
	src  string
}

func closureProjBaseRows() []closureProjBaseRow {
	rows := []closureProjBaseRow{
		{"A by-value struct parameter with a pointer field", `package p

type Sub struct{ value int }
type Cfg struct {
	sub  *Sub
	rate int
}

func a(cfg Cfg) {
	go func() {
		_ = cfg.sub.value
	}()
}
`},
		{"C cell holding a pointer copied out of a parameter's field", `package p

type T struct{ n int }
type Outer struct{ inner *T }

func c(p *Outer) {
	q := p.inner
	go func() {
		_ = q.n
	}()
}
`},
		{"E pointer parameter", `package p

type T struct{ n int }

func e(p *T) {
	go func() {
		_ = p.n
	}()
}
`},
		{"O scalar field of a fresh pointer literal (clean control)", `package p

type T struct{ n int }

func o(v int) {
	w := &T{n: v}
	go func() {
		_ = w.n
	}()
}
`},
	}
	for _, holder := range closureProjHolders {
		for _, foreign := range []string{"pointer", "slice", "map", "interface", "array", "global", "call", "preloop"} {
			if holder == "loop-local pointer literal" && foreign == "preloop" {
				continue // the same program as pointer literal/preloop
			}
			for _, access := range []string{"read", "write"} {
				key := holder + "/" + foreign + "/" + access
				name := key
				if l, ok := closureProjShapeLetters[key]; ok {
					name = l + " " + key
				}
				rows = append(rows, closureProjBaseRow{name, closureProjGridSrc(holder, foreign, access)})
			}
		}
	}
	return rows
}

func TestClosureProjNeverLosesAReportBaseMade(t *testing.T) {
	for _, row := range closureProjBaseRows() {
		want, ok := closureProjBaseWant[row.name]
		if !ok {
			t.Errorf("%s: no recorded pre-#117 result", row.name)
			continue
		}
		if got := advDiagLines(t, row.src, ""); !slices.Equal(got, want) {
			t.Errorf("%s:\n got: %q\nwant: %q (pre-#117, 80752ac)\n%s", row.name, got, want, row.src)
		}
	}
}

// closureProjBaseWant is what the analyzer reported for each row before #117, recorded at
// stack/analysis-2 62df406, whose analyzer sources equal 80752ac (the two differ only in
// closure_publish_test.go).
var closureProjBaseWant = map[string][]string{
	"A by-value struct parameter with a pointer field":           {"10: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter cfg (line 9)"},
	"C cell holding a pointer copied out of a parameter's field": {"8: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 6)"},
	"E pointer parameter": {"6: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 5)"},
	"O scalar field of a fresh pointer literal (clean control)": nil,
	"F by-value literal/pointer/read":                           {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"by-value literal/pointer/write":                            {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"by-value literal/slice/read":                               {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"by-value literal/slice/write":                              {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"by-value literal/map/read":                                 {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"by-value literal/map/write":                                {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"by-value literal/interface/read":                           {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"by-value literal/interface/write":                          {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"by-value literal/array/read":                               {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"by-value literal/array/write":                              {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"by-value literal/global/read":                              {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "17: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"by-value literal/global/write":                             {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "17: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"by-value literal/call/read":                                {"19: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 18)"},
	"by-value literal/call/write":                               {"19: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 18)"},
	"by-value literal/preloop/read":                             {"21: SAFE003: composite literal is used after it was captured by a goroutine (line 18)"},
	"by-value literal/preloop/write":                            {"21: SAFE003: composite literal is used after it was captured by a goroutine (line 18)"},
	"G zero value plus field store/pointer/read":                {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"zero value plus field store/pointer/write":                 {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"zero value plus field store/slice/read":                    {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"zero value plus field store/slice/write":                   {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"zero value plus field store/map/read":                      {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"zero value plus field store/map/write":                     {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"zero value plus field store/interface/read":                {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"zero value plus field store/interface/write":               {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"zero value plus field store/array/read":                    {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"zero value plus field store/array/write":                   {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"zero value plus field store/global/read":                   {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"zero value plus field store/global/write":                  {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"zero value plus field store/call/read":                     {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"zero value plus field store/call/write":                    {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"zero value plus field store/preloop/read":                  {"22: SAFE003: composite literal is used after it was captured by a goroutine (line 19)"},
	"zero value plus field store/preloop/write":                 {"22: SAFE003: composite literal is used after it was captured by a goroutine (line 19)"},
	"H pointer literal/pointer/read":                            {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"N pointer literal/pointer/write":                           {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"I pointer literal/slice/read":                              {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"pointer literal/slice/write":                               {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"K pointer literal/map/read":                                {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"pointer literal/map/write":                                 {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"Q pointer literal/interface/read":                          {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"pointer literal/interface/write":                           {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"P pointer literal/array/read":                              {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"pointer literal/array/write":                               {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"pointer literal/global/read":                               {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "17: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"pointer literal/global/write":                              {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "17: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"L pointer literal/call/read":                               {"19: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 18)"},
	"pointer literal/call/write":                                {"19: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 18)"},
	"M pointer literal/preloop/read":                            {"21: SAFE003: composite literal is used after it was captured by a goroutine (line 18)"},
	"pointer literal/preloop/write":                             {"21: SAFE003: composite literal is used after it was captured by a goroutine (line 18)"},
	"H2 pointer literal plus field store/pointer/read":          {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"pointer literal plus field store/pointer/write":            {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"pointer literal plus field store/slice/read":               {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"pointer literal plus field store/slice/write":              {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"pointer literal plus field store/map/read":                 {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"pointer literal plus field store/map/write":                {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"pointer literal plus field store/interface/read":           {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"pointer literal plus field store/interface/write":          {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"pointer literal plus field store/array/read":               {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"pointer literal plus field store/array/write":              {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"pointer literal plus field store/global/read":              {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"pointer literal plus field store/global/write":             {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"pointer literal plus field store/call/read":                {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"pointer literal plus field store/call/write":               {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"pointer literal plus field store/preloop/read":             {"22: SAFE003: composite literal is used after it was captured by a goroutine (line 19)"},
	"pointer literal plus field store/preloop/write":            {"22: SAFE003: composite literal is used after it was captured by a goroutine (line 19)"},
	"J nested pointer literal/pointer/read":                     {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal/pointer/write":                      {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal/slice/read":                         {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"nested pointer literal/slice/write":                        {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"nested pointer literal/map/read":                           {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"nested pointer literal/map/write":                          {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"nested pointer literal/interface/read":                     {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"nested pointer literal/interface/write":                    {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"nested pointer literal/array/read":                         {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal/array/write":                        {"16: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal/global/read":                        {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "17: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"nested pointer literal/global/write":                       {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "17: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"nested pointer literal/call/read":                          {"19: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 18)"},
	"nested pointer literal/call/write":                         {"19: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 18)"},
	"nested pointer literal/preloop/read":                       {"21: SAFE003: composite literal is used after it was captured by a goroutine (line 18)"},
	"nested pointer literal/preloop/write":                      {"21: SAFE003: composite literal is used after it was captured by a goroutine (line 18)"},
	"nested pointer literal plus field store/pointer/read":      {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal plus field store/pointer/write":     {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal plus field store/slice/read":        {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"nested pointer literal plus field store/slice/write":       {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"nested pointer literal plus field store/map/read":          {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"nested pointer literal plus field store/map/write":         {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"nested pointer literal plus field store/interface/read":    {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"nested pointer literal plus field store/interface/write":   {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"nested pointer literal plus field store/array/read":        {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal plus field store/array/write":       {"17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"nested pointer literal plus field store/global/read":       {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"nested pointer literal plus field store/global/write":      {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"nested pointer literal plus field store/call/read":         {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"nested pointer literal plus field store/call/write":        {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"nested pointer literal plus field store/preloop/read":      {"22: SAFE003: composite literal is used after it was captured by a goroutine (line 19)"},
	"nested pointer literal plus field store/preloop/write":     {"22: SAFE003: composite literal is used after it was captured by a goroutine (line 19)"},
	"loop-local pointer literal/pointer/read":                   {"16: SAFE003: parameter p is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"loop-local pointer literal/pointer/write":                  {"16: SAFE003: parameter p is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"loop-local pointer literal/slice/read":                     {"16: SAFE003: parameter xs is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"loop-local pointer literal/slice/write":                    {"16: SAFE003: parameter xs is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter xs (line 14)"},
	"loop-local pointer literal/map/read":                       {"16: SAFE003: parameter m is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"loop-local pointer literal/map/write":                      {"16: SAFE003: parameter m is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter m (line 14)"},
	"loop-local pointer literal/interface/read":                 {"16: SAFE003: parameter i is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"loop-local pointer literal/interface/write":                {"16: SAFE003: parameter i is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter i (line 14)"},
	"loop-local pointer literal/array/read":                     {"16: SAFE003: parameter p is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"loop-local pointer literal/array/write":                    {"16: SAFE003: parameter p is used after it was captured by a goroutine (line 17)", "17: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter p (line 14)"},
	"loop-local pointer literal/global/read":                    {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"loop-local pointer literal/global/write":                   {"18: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias package variable gp (line 13)", "18: SAFE004: the closure is captured by a goroutine but also escapes: stored in package variable gp (line 13)"},
	"loop-local pointer literal/call/read":                      {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
	"loop-local pointer literal/call/write":                     {"20: SAFE002: the closure is captured by a goroutine but is not owned here: it may alias result of testmod/p.get (not known to return a fresh value) (line 19)"},
}
