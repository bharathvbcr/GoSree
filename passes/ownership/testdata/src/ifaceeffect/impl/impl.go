package impl

import "ifaceeffect/contract"

var globalEntry *contract.Entry // want "SAFE006"

// goodLogger conforms to every annotation on contract.Logger.
type goodLogger struct {
	last int
}

func (g *goodLogger) Info(e *contract.Entry) { // want Info:"ownership summary"
	_ = e.Msg
}

func (g *goodLogger) Emit(e *contract.Entry) { // want Emit:"ownership summary"
	// Emit is only //gosree:noescape (not //gosree:readonly), so mutating receiver or e is allowed.
	g.last = e.Count
	e.Count++
}

func (g *goodLogger) Request(req *contract.Entry, resp *contract.Entry) { // want Request:"ownership summary"
	// Only req is readonly+noescape; mutating receiver and resp is allowed.
	g.last = req.Count
	resp.Msg = req.Msg
}

// badGlobalLogger retains e in a package variable, violating //gosree:noescape.
type badGlobalLogger struct{}

func (b *badGlobalLogger) Info(e *contract.Entry) { // want Info:"ownership summary" "SAFE011: .*violates //gosree:noescape"
	globalEntry = e
}

func (b *badGlobalLogger) Emit(e *contract.Entry) { // want Emit:"ownership summary" "SAFE011: .*violates //gosree:noescape"
	globalEntry = e
}

func (b *badGlobalLogger) Request(req *contract.Entry, resp *contract.Entry) { // want Request:"ownership summary" "SAFE011: .*violates //gosree:noescape"
	globalEntry = req
}

// badLinkLogger stores e in a receiver field (creating a Link), violating //gosree:noescape
// on both receiver and parameter e, and mutating receiver (violating //gosree:readonly).
type badLinkLogger struct {
	saved *contract.Entry
}

func (b *badLinkLogger) Info(e *contract.Entry) { // want Info:"ownership summary" "SAFE011: .*noescape.*receiver" "SAFE011: .*noescape.*parameter \"e\"" "SAFE011: .*readonly.*receiver"
	b.saved = e
}

func (b *badLinkLogger) Emit(e *contract.Entry) { // want Emit:"ownership summary" "SAFE011: .*noescape.*receiver" "SAFE011: .*noescape.*parameter \"e\""
	b.saved = e
}

func (b *badLinkLogger) Request(req *contract.Entry, resp *contract.Entry) { // want Request:"ownership summary" "SAFE011: .*noescape.*parameter \"req\""
	b.saved = req
}

// badWriteLogger mutates e, violating //gosree:readonly.
type badWriteLogger struct{}

func (b *badWriteLogger) Info(e *contract.Entry) { // want Info:"ownership summary" "SAFE011: .*violates //gosree:readonly"
	e.Count++
}

func (b *badWriteLogger) Emit(e *contract.Entry) { // want Emit:"ownership summary"
	e.Count++
}

func (b *badWriteLogger) Request(req *contract.Entry, resp *contract.Entry) { // want Request:"ownership summary" "SAFE011: .*violates //gosree:readonly"
	req.Count++
	resp.Count++
}

// badReturner returns e (linking param 1 to result 0), violating //gosree:noescape.
type badReturner struct{}

func (b *badReturner) Inspect(e *contract.Entry) *contract.Entry { // want Inspect:"ownership summary" "SAFE011: .*violates //gosree:noescape"
	return e
}

// goodReturner returns a fresh copy, satisfying //gosree:noescape.
type goodReturner struct{}

func (g *goodReturner) Inspect(e *contract.Entry) *contract.Entry { // want Inspect:"ownership summary"
	return &contract.Entry{Msg: e.Msg, Count: e.Count}
}
