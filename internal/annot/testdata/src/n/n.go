package n

import "sync"

type S struct {
	mu sync.Mutex
	a  int // gosree:guarded_by mu // want `SAFE007: "// gosree:guarded_by mu" is not a gosree directive, so it has no effect: write it as //gosree:guarded_by mu`
	b  int //Gosree:guardedby mu // want `SAFE007: "//Gosree:guardedby mu" is not a gosree directive`
	c  int //gosree:guarded_by	mu
	d  int //gosree:gaurded_by mu // want `SAFE007: unknown directive //gosree:gaurded_by \(did you mean //gosree:guarded_by\?`
}

// GOSREE:ISO p // want `SAFE007: "// GOSREE:ISO p" is not a gosree directive, so it has no effect: write it as //gosree:iso p`
func loud(p *int) { _ = p }

// gosree: // want `SAFE007: "// gosree:" is not a gosree directive`
func empty() {}

// Prose is not a directive.
//
// gosree: this lock is held by the caller
// gosree: see the docs
// Gosree: unsafe.Pointer is never used here.
// gosree:isolation is a design note
func prose() {}

func hatches() {
	//gosree:unsafe // want `SAFE007: //gosree:unsafe needs rule ID\(s\) and a reason after the directive`
	_ = 1
	//gosree:unsafe ​ // want `SAFE007: //gosree:unsafe needs rule ID\(s\) and a reason after the directive: "\\u200b" has no visible letter or digit`
	_ = 2
	//gosree:unsafe	SAFE001	tab-separated reason
	_ = 3
	//gosree:unsafe SAFE001 reviewed
	//gosree:unsafe SAFE001 reviewed twice // want `SAFE007: //gosree:unsafe repeats a //gosree:unsafe for SAFE001 that already covers exactly this code`
	_ = 4
	if true {
		_ = 5
	} else { //gosree:unsafe SAFE001 else // want `SAFE007: //gosree:unsafe on the line of an opening brace covers nothing`
		_ = 6
	}
	//gosree:unsafe missing rule id // want `SAFE007: //gosree:unsafe needs explicit rule ID\(s\) before the reason; "missing" is not a known rule ID`
	_ = 7
	//gosree:unsafe BOGUS999 unknown rule // want `SAFE007: //gosree:unsafe needs explicit rule ID\(s\) before the reason; "BOGUS999" is not a known rule ID`
	_ = 8
	//gosree:unsafe SAFE001,SAFE001 duplicate rule // want `SAFE007: //gosree:unsafe lists duplicate rule ID SAFE001`
	_ = 9
	//gosree:unsafe SAFE007 cannot suppress malformed // want `SAFE007: //gosree:unsafe cannot suppress SAFE007`
	_ = 10
	//gosree:unsafe SAFE001 // want `SAFE007: //gosree:unsafe needs a reason after the rule ID\(s\)`
	_ = 11
}

// Inline parameter directives.
func inline(a, b *int /*gosree:mub*/, c *int /*gosree:rob c*/) {}

func inlineBad(a /*gosree:mub*/ *int) {} // want `SAFE007: //gosree:mub is inside the declaration of a; write it directly after the parameter's type`

func inlineResult() (r *int /*gosree:rob*/) { return nil } // want `SAFE007: //gosree:rob on a result`

//gosree:iso p, p // want `SAFE007: //gosree:iso names "p" twice`
func dupIso(p *int) {}

//gosree:iso p, nosuch // want `SAFE007: //gosree:iso names "nosuch", which is not a parameter of partial`
func partial(p *int) {}

//gosree:imm extra // want `SAFE007: //gosree:imm takes no arguments`
type I struct{}

func binding() {
	x := 1
	//gosree:rob
	b := &x //gosree:mut // want `SAFE007: //gosree:mut conflicts with the //gosree:rob directive already on this statement`
	_ = b
}
