package caller

import (
	"bufio"
	"bytes"
	"net"
	"net/http"
	"strings"
	"time"

	"ifaceeffect/contract"
)

// annotatedNoEscapeAllowsMove calls //gosree:noescape Info before moving e to a goroutine.
func annotatedNoEscapeAllowsMove(l contract.Logger) {
	e := &contract.Entry{Msg: "hello"}
	l.Info(e)
	go func() {
		e.Msg = "moved"
	}()
}

// annotatedParamScopedAllowsMove calls //gosree:noescape req before moving req to a goroutine.
func annotatedParamScopedAllowsMove(l contract.Logger) {
	req := &contract.Entry{Msg: "req"}
	resp := &contract.Entry{}
	l.Request(req, resp)
	go func() {
		req.Msg = "moved"
	}()
}

type localLogger struct{}

func (localLogger) Info(e *contract.Entry) { _ = e.Msg } // want Info:"ownership summary"
func (localLogger) Emit(e *contract.Entry) {}            // want Emit:"ownership summary"
func (localLogger) Request(req, resp *contract.Entry) {} // want Request:"ownership summary"

// annotatedReadOnlyAllowsHandlerRead calls //gosree:readonly Info in an HTTP handler without SAFE008.
func annotatedReadOnlyAllowsHandlerRead(mux *http.ServeMux) {
	var l contract.Logger = localLogger{}
	shared := &contract.Entry{Msg: "cfg"}
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		l.Info(shared)
	})
}

// unannotatedRemainsPessimistic verifies that an unannotated interface still triggers SAFE004.
func unannotatedRemainsPessimistic(l contract.OpaqueLogger) {
	e := &contract.Entry{Msg: "opaque"}
	l.Log(e)
	go func() { // want "SAFE004"
		e.Msg = "moved"
	}()
}

// curatedStdlibSummaries verifies curated stdlib registry entries work without false positives.
func curatedStdlibSummaries(ln net.Listener, raw []byte) {
	trimmed := strings.TrimSpace("  ok  ")
	cloned := bytes.Clone(raw)
	go func(s string, b []byte) {
		_ = len(s) + len(b)
	}(trimmed, cloned)

	conn, err := ln.Accept()
	if err == nil {
		go func(c net.Conn) {
			_ = c.SetWriteDeadline(time.Now().Add(time.Second))
			_ = c.Close()
		}(conn)
	}

	br := bufio.NewReader(bytes.NewReader([]byte("abc")))
	_, _ = br.ReadByte()
	go func(r *bufio.Reader) {
		_, _ = r.ReadByte()
	}(br)
}
