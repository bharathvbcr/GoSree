package ownership_test

import (
	"strconv"
	"strings"
	"testing"
)

// slog.Handler is an interface, so a shareable override for it would trust every implementation,
// including a user handler whose methods write its own fields. That is the hole #98 closed for
// net.Listener; only the concrete *slog.TextHandler and *slog.JSONHandler stay shareable. A user
// handler boxed as slog.Handler and handed to a goroutine is ordinary mutable memory, so a later
// write by the creator must be reported, directly or through a helper that returns the interface.
func TestSlogHandlerInterfaceIsNotShareable(t *testing.T) {
	const head = `package p

import (
	"context"
	"log/slog"
)

type mutHandler struct{ n int }

func (h *mutHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *mutHandler) Handle(context.Context, slog.Record) error {
	h.n++
	return nil
}
func (h *mutHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *mutHandler) WithGroup(string) slog.Handler      { return h }

func box(h *mutHandler) slog.Handler { return h }
`
	cases := map[string]string{
		"boxed": `
func viaHandler() {
	fh := &mutHandler{}
	var h slog.Handler = fh
	go func() { _ = h.Handle(context.Background(), slog.Record{}) }()
	fh.n = 5
}
`,
		"helper": `
func viaHandlerHelper() {
	fh := &mutHandler{}
	h := box(fh)
	go func() { _ = h.Handle(context.Background(), slog.Record{}) }()
	fh.n = 7
}
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			src := head + body
			want := 0
			for i, line := range strings.Split(src, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "fh.n = ") {
					want = i + 1
				}
			}
			got := advDiagLines(t, src, "SAFE003")
			for _, d := range got {
				if strings.HasPrefix(d, strconv.Itoa(want)+":") {
					return
				}
			}
			t.Fatalf("want SAFE003 at line %d (creator writes a slog.Handler implementation a goroutine holds), got %v", want, got)
		})
	}
}
