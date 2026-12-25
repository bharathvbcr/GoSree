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

// BenchmarkOracleEightStdlibHotPaths measures baseline timings (unpatched Go
// compiler, non-race and -race) on representative read-only and non-escaping
// hot paths across all 8 oracle standard library packages:
// bytes, strings, strconv, sort, bufio, io, encoding/json, net/http.
//
// Note: These are unpatched toolchain baselines (not compiler-generated
// before/after speedups, since internal/compilebridge is a verification and IR
// pass prototype rather than a patched cmd/compile code generator).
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

// BenchmarkOracleVerifyCompileOverhead measures the compile-time latency and
// memory overhead of running verification, sound IR passes, and export-data
// serialization across all 8 real oracle standard library packages.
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
