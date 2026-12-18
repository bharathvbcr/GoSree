package gusseterr

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestPackageWireSizeAndEncodePackageInto(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x1234, 0x5678))
	cases := []struct {
		name  string
		funcs []FuncIR
	}{
		{"empty", nil},
		{"single_small", callChain(4)},
		{"medium_over_4k", callChain(80)},
		{"random_graph", adv5Graph(rng)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := EncodePackage(tc.funcs)
			if err != nil {
				t.Fatalf("EncodePackage: %v", err)
			}
			size, err := packageWireSize(tc.funcs, MaxFrameBytes)
			if err != nil {
				t.Fatalf("packageWireSize: %v", err)
			}
			if size != len(want) {
				t.Fatalf("packageWireSize = %d, want %d", size, len(want))
			}

			dst := make([]byte, size)
			n, err := encodePackageInto(dst, tc.funcs, MaxFrameBytes)
			if err != nil {
				t.Fatalf("encodePackageInto: %v", err)
			}
			if n != len(want) {
				t.Fatalf("encodePackageInto wrote %d bytes, want %d", n, len(want))
			}
			if !bytes.Equal(dst[:n], want) {
				t.Fatalf("encodePackageInto output diverged from EncodePackage")
			}

			// Undersized destination buffer must fail cleanly without panicking.
			if size > 0 {
				short := make([]byte, size-1)
				if _, err := encodePackageInto(short, tc.funcs, MaxFrameBytes); err == nil {
					t.Fatalf("expected error for undersized destination buffer (%d < %d)", len(short), size)
				}
			}

			// Tight maxFrameBytes must fail with ErrLimitExceeded.
			if _, err := packageWireSize(tc.funcs, size-1); !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("packageWireSize(size-1) err = %v, want ErrLimitExceeded", err)
			}
			if _, err := encodePackageInto(dst, tc.funcs, size-1); !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("encodePackageInto(size-1) err = %v, want ErrLimitExceeded", err)
			}
		})
	}
}

func TestEncodePackageIntoValidationErrors(t *testing.T) {
	badTerm := []FuncIR{{
		SlotFlags: []uint8{0},
		Blocks:    []BlockIR{{Term: Terminator{Kind: 99}}},
	}}
	size, err := packageWireSize(badTerm, MaxFrameBytes)
	if err != nil {
		t.Fatalf("packageWireSize(badTerm) unexpected err: %v", err)
	}
	if _, err := encodePackageInto(make([]byte, size), badTerm, MaxFrameBytes); err == nil || !strings.Contains(err.Error(), "invalid terminator") {
		t.Fatalf("encodePackageInto(badTerm) err = %v, want invalid terminator", err)
	}

	badOp := []FuncIR{{
		SlotFlags: []uint8{0},
		Blocks: []BlockIR{{
			Ops:  []OpIR{{Kind: 99, SiteID: 1}},
			Term: Terminator{Kind: TermStop},
		}},
	}}
	size, err = packageWireSize(badOp, MaxFrameBytes)
	if err != nil {
		t.Fatalf("packageWireSize(badOp) unexpected err: %v", err)
	}
	if _, err := encodePackageInto(make([]byte, size), badOp, MaxFrameBytes); err == nil || !strings.Contains(err.Error(), "invalid kind") {
		t.Fatalf("encodePackageInto(badOp) err = %v, want invalid kind", err)
	}
}
