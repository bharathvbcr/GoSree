package contract

type Entry struct {
	Msg   string
	Count int
}

// Logger has checked interface-method effect annotations.
type Logger interface {
	//gosree:readonly
	//gosree:noescape
	Info(e *Entry)

	//gosree:noescape
	Emit(e *Entry)

	//gosree:readonly req
	//gosree:noescape req
	Request(req *Entry, resp *Entry)
}

// OpaqueLogger is intentionally unannotated and must remain pessimistic.
type OpaqueLogger interface {
	Log(e *Entry)
}

// Returner tests that returning a //gosree:noescape argument is rejected via Link checking.
type Returner interface {
	//gosree:noescape
	Inspect(e *Entry) *Entry
}
