// Package promise tests //gosree:noescape on interface methods.
package promise

type T struct{ n int }

type I interface {
	//gosree:noescape
	All(p, q *T)

	//gosree:noescape q
	One(p, q *T)

	//gosree:noescape p, q
	//gosree:noescape r
	Both(p, q *T, _ int, r *T)

	Line(p *T) //gosree:noescape p

	//gosree:noescape
	Unnamed(*T, int)

	//gosree:noescape x // want `SAFE007: //gosree:noescape names "x", which is not a parameter of Wrong`
	Wrong(p *T)

	//gosree:noescape p, p // want `SAFE007: //gosree:noescape names "p" twice`
	Twice(p *T)

	//gosree:noescape _ // want `SAFE007: //gosree:noescape names "_", which is not a parameter of Blank`
	Blank(_ *T)

	//gosree:noescape p
	//gosree:noescape // want `SAFE007: //gosree:noescape repeats an earlier //gosree:noescape on Again`
	Again(p, q *T)

	//gosree:noescape // want `SAFE007: //gosree:noescape must be on a method of an interface, not on an embedded interface or a union`
	E

	Inside(p *T /*gosree:noescape*/) // want `SAFE007: //gosree:noescape cannot be written inside a parameter list`
}

type E interface{ Do() }

type G[P any] interface {
	//gosree:noescape v
	Generic(v P)
}

//gosree:noescape p // want `SAFE007: //gosree:noescape must be on a method of an interface`
func f(p *T) {}

type s struct {
	n *T //gosree:noescape // want `SAFE007: //gosree:noescape must be on a method of an interface`
}

type alias = interface {
	//gosree:noescape p // want `SAFE007: //gosree:noescape must be on a method of a declared interface type`
	Aliased(p *T)
}

func local() {
	var _ interface {
		//gosree:noescape p // want `SAFE007: //gosree:noescape must be on a method of a declared interface type`
		Literal(p *T)
	}
	type in interface {
		//gosree:noescape p
		Local(p *T)
	}
}

// gosree:noescape // want `SAFE007: "// gosree:noescape" is not a gosree directive, so it has no effect: write it as //gosree:noescape`

//gosree:noescpe // want `SAFE007: unknown directive //gosree:noescpe \(did you mean //gosree:noescape\?`

// gosree: values that do not escape are fine, says this prose.

//gosree:no-escape // want `SAFE007: unknown directive //gosree:no-escape \(did you mean //gosree:noescape\?`

type TwoOnALine interface {
	/* want `SAFE007: //gosree:noescape has //gosree:noescape after it on the same line` */ //gosree:noescape //gosree:noescape
	Neither(e *int)
}
