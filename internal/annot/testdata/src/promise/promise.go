// Package promise tests //gosree:noescape and //gosree:readonly on interface methods.
package promise

type T struct{ n int }

type I interface {
	//gosree:noescape
	All(p, q *T)

	//gosree:readonly q
	One(p, q *T)

	//gosree:noescape p, q
	//gosree:readonly p
	Both(p, q *T, _ int, r *T)

	Line(p *T) //gosree:noescape p

	//gosree:readonly
	Unnamed(*T, int)

	//gosree:noescape x // want `SAFE007: //gosree:noescape names "x", which is not a parameter of Wrong`
	Wrong(p *T)

	//gosree:noescape p, p // want `SAFE007: //gosree:noescape names "p" twice`
	Twice(p *T)

	//gosree:readonly _ // want `SAFE007: //gosree:readonly names "_", which is not a parameter of Blank`
	Blank(_ *T)

	//gosree:readonly p
	//gosree:readonly // want `SAFE007: //gosree:readonly repeats an earlier //gosree:readonly on Again`
	Again(p, q *T)

	//gosree:noescape // want `SAFE007: //gosree:noescape must be on a method of an interface, not on an embedded interface or a union`
	E

	Inside(p *T /*gosree:readonly*/) // want `SAFE007: //gosree:readonly cannot be written inside a parameter list`
}

type E interface{ Do() }

type G[P any] interface {
	//gosree:readonly v
	Generic(v P)
}

//gosree:noescape p // want `SAFE007: //gosree:noescape must be on a method of an interface`
func f(p *T) {}

type s struct {
	n *T //gosree:readonly // want `SAFE007: //gosree:readonly must be on a method of an interface`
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

// gosree:readonly // want `SAFE007: "// gosree:readonly" is not a gosree directive, so it has no effect: write it as //gosree:readonly`

//gosree:noescpe // want `SAFE007: unknown directive //gosree:noescpe \(did you mean //gosree:noescape\?`

// gosree: read-only values are fine to share, says this prose.

//gosree:read-only // want `SAFE007: unknown directive //gosree:read-only \(did you mean //gosree:readonly\?`

type TwoOnALine interface {
	/* want `SAFE007: //gosree:noescape has //gosree:readonly after it on the same line` */ //gosree:noescape //gosree:readonly
	Neither(e *int)
}
