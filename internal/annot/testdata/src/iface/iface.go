package iface

type Entry struct {
	Msg string
}

type Logger interface {
	//gosree:readonly
	//gosree:noescape
	Info(e *Entry) // want Info:"noescape,readonly"

	//gosree:noescape
	Emit(e *Entry) // want Emit:"noescape"

	//gosree:readonly
	Peek(e *Entry) // want Peek:"readonly"

	//gosree:readonly req
	//gosree:noescape req
	Request(req *Entry, resp *Entry) // want Request:"noescape,readonly"

	Plain(e *Entry)
}

type Bad interface {
	//gosree:readonly
	//gosree:readonly // want "SAFE007: .*repeats"
	Dup(e *Entry) // want Dup:"readonly"

	//gosree:noescape missing // want "SAFE007: .*not a named parameter"
	BadParam(e *Entry)

	//gosree:readonly e, e // want "SAFE007: .*twice"
	DupParam(e *Entry)

	//gosree:readonly // want "SAFE007: .*embedded interface"
	Logger

	// gosree:noescape // want "SAFE007: .*is not a gosree directive"
	NearMiss(e *Entry)

	InList(e *Entry /*gosree:readonly*/) // want "SAFE007: .*cannot be written inside a parameter list"
}

type S struct {
	//gosree:readonly // want "SAFE007: .*must be on an interface method"
	x int
}

//gosree:noescape // want "SAFE007: .*must be on an interface method"
func NotAnIface(e *Entry) {}
