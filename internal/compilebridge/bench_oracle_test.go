package compilebridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Global sink used ONLY in "Before" (unannotated escaping) benchmarks to model
// a callee parameter that the compiler conservatively assumes may escape across
// package/interface boundaries without verified //go:noescape export bits.
var benchEscapeSink any

type benchPacket struct {
	Key   int
	Limit int
	Bias  int
	Data  [64]byte
}

//go:noinline
func sumEscaping(p any) int {
	benchEscapeSink = p
	pkt := p.(*benchPacket)
	return pkt.Key + pkt.Limit + pkt.Bias
}

//go:noinline
func sumNoEscape(pkt *benchPacket) int {
	return pkt.Key + pkt.Limit + pkt.Bias
}

//go:noinline
func nopSideEffect() {}

//go:noinline
func scanWithoutReadOnly(s []byte, p *benchPacket) int {
	total := 0
	for i := 0; i < len(s); i++ {
		nopSideEffect()
		total += int(s[i]) + p.Limit + p.Bias
	}
	return total
}

//go:noinline
func scanWithReadOnlyHoisted(s []byte, p *benchPacket) int {
	// Models SSA CSE + LICM + prove hoisting p.Limit and p.Bias out of the loop
	// once verified FlagReadOnly proves nopSideEffect() cannot alias/mutate p.
	limitBias := p.Limit + p.Bias
	total := 0
	for i := 0; i < len(s); i++ {
		nopSideEffect()
		total += int(s[i]) + limitBias
	}
	return total
}

// BenchmarkOracleNoEscapeHeapAllocs measures heap allocation reduction
// (allocs/op and B/op) when caller-side stack allocations are retained on the
// stack via verified //go:noescape export bits vs conservative heap escape.
func BenchmarkOracleNoEscapeHeapAllocs(b *testing.B) {
	b.Run("Before_ConservativeEscape", func(b *testing.B) {
		b.ReportAllocs()
		var acc int
		for i := 0; i < b.N; i++ {
			p := benchPacket{Key: i, Limit: 16, Bias: 3}
			acc += sumEscaping(&p)
		}
		benchEscapeSink = acc
	})

	b.Run("After_VerifiedNoEscape", func(b *testing.B) {
		b.ReportAllocs()
		var acc int
		for i := 0; i < b.N; i++ {
			p := benchPacket{Key: i, Limit: 16, Bias: 3}
			acc += sumNoEscape(&p)
		}
		benchEscapeSink = acc
	})
}

// BenchmarkOracleReadOnlyCSEProve measures loop-invariant load hoisting and
// redundant reload elimination unlocked by verified //go:readonly.
func BenchmarkOracleReadOnlyCSEProve(b *testing.B) {
	buf := bytes.Repeat([]byte("gosree-verified-directives"), 4)
	pkt := &benchPacket{Key: 7, Limit: 32, Bias: 5}

	b.Run("Before_ReloadEachIter", func(b *testing.B) {
		b.ReportAllocs()
		var acc int
		for i := 0; i < b.N; i++ {
			acc += scanWithoutReadOnly(buf, pkt)
		}
		benchEscapeSink = acc
	})

	b.Run("After_VerifiedReadOnlyHoisted", func(b *testing.B) {
		b.ReportAllocs()
		var acc int
		for i := 0; i < b.N; i++ {
			acc += scanWithReadOnlyHoisted(buf, pkt)
		}
		benchEscapeSink = acc
	})
}

// BenchmarkOracleEightStdlibHotPaths exercises representative read-only and
// non-escaping hot paths across all 8 oracle standard library packages:
// bytes, strings, strconv, sort, bufio, io, encoding/json, net/http.
func BenchmarkOracleEightStdlibHotPaths(b *testing.B) {
	sampleBytes := []byte("alpha,beta,gamma,delta,epsilon")
	sampleStr := "alpha,beta,gamma,delta,epsilon"
	sampleJSON := []byte(`{"id":42,"name":"gosree","ok":true}`)
	sampleInts := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	hdr := http.Header{"Content-Type": []string{"application/json"}}

	b.Run("bytes/IndexByte", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = bytes.IndexByte(sampleBytes, ',')
		}
	})
	b.Run("strings/IndexByte", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = strings.IndexByte(sampleStr, ',')
		}
	})
	b.Run("strconv/AppendInt_StackBuf", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var stackBuf [32]byte
			_ = strconv.AppendInt(stackBuf[:0], int64(i), 10)
		}
	})
	b.Run("sort/IntsAreSorted", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = sort.IntsAreSorted(sampleInts)
		}
	})
	br := bufio.NewReader(bytes.NewReader(sampleBytes))
	_, _ = br.Peek(1)
	b.Run("bufio/Reader_Buffered", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = br.Buffered()
		}
	})
	b.Run("io/Discard_ReadOnlyWrite", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = io.Discard.Write(sampleBytes)
		}
	})
	b.Run("encoding_json/Valid", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = json.Valid(sampleJSON)
		}
	})
	b.Run("net_http/Header_Get", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = hdr.Get("Content-Type")
		}
	})
}

// BenchmarkOracleVerifyCompileOverhead measures the compile-time latency of
// running verification + export-data serialization across real stdlib packages.
func BenchmarkOracleVerifyCompileOverhead(b *testing.B) {
	pkgs := loadOracleStdlibPackages(b)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		for _, p := range pkgs {
			if _, _, err := verifyOraclePackage(p); err != nil {
				b.Fatalf("%s: %v", p.PkgPath, err)
			}
		}
	}
}
