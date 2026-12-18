package pathdeferloop

import "io"

type H struct{ w io.WriteCloser }

type node struct {
	w    io.WriteCloser
	next *node
}

func open() io.WriteCloser { return nil }

func deferInLoopWritten(h *H) {
	for i := 0; i < 2; i++ {
		_, _ = h.w.Write(nil)
		defer h.w.Close() // want "ERR005"
	}
}

func deferInLoopUnwrittenAfterReplace(h *H) {
	for i := 0; i < 2; i++ {
		h.w = open()
		defer h.w.Close()
	}
}

func deferInLoopNewHolderPerIter(head *node) {
	for n := head; n != nil; n = n.next {
		defer n.w.Close()
		n.w = open()
		_, _ = n.w.Write(nil)
	}
}

func deferInLoopSameHolderBackEdge(h *H) {
	for i := 0; i < 2; i++ {
		defer h.w.Close() // want "ERR005"
		h.w = open()
		_, _ = h.w.Write(nil)
	}
}
