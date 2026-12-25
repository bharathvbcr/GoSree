package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestExecStreams: Start of an exec.Cmd lends what Stdin, Stdout and Stderr are set to to its goroutines until
// Wait returns. An end of an io.Pipe is safe to use meanwhile, and a Start that fails starts none.
func TestExecStreams(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"execstreams/execstreams.go": `package execstreams

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"os/exec"
	"strings"
)

func a1() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func a2() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_ = cmd.Wait()
	_, _ = in.ReadByte()
}
func a3() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Run()
	_, _ = in.ReadByte()
}
func a4() {
	pr, pw := io.Pipe()
	cmd := exec.Command("cat")
	cmd.Stdin = pr
	_ = cmd.Start()
	_, _ = pw.Write(nil)
	_ = pw.Close()
	_ = cmd.Wait()
}
func a5() {
	pr, pw := io.Pipe()
	cmd := exec.Command("cat")
	cmd.Stdout = pw
	_ = cmd.Start()
	s := bufio.NewScanner(pr)
	for s.Scan() {
	}
	_ = cmd.Wait()
}
func a6() {
	f, _ := os.Open("x")
	cmd := exec.Command("cat")
	cmd.Stdin = f
	_ = cmd.Start()
	_ = f.Close()
	_ = cmd.Wait()
}
func b2() {
	var b bytes.Buffer
	b.WriteString("x")
	cmd := exec.Command("cat")
	cmd.Stdin = &b
	_ = cmd.Start()
	b.WriteString("y") // want "SAFE003"
	_ = cmd.Wait()
}
func b3() {
	data := []byte("x")
	cmd := exec.Command("cat")
	cmd.Stdin = bytes.NewReader(data)
	_ = cmd.Start()
	data[0] = 1 // want "SAFE003"
	_ = cmd.Wait()
}
func b5() error {
	var out, in bytes.Buffer
	cmd := exec.Command("cat")
	cmd.Stdin = &in
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := cmd.Wait(); err != nil {
		return err
	}
	in.Reset()
	return nil
}
func b7(r io.Reader) { cmd := exec.Command("cat"); cmd.Stdin = r; _ = cmd.Start(); _ = cmd.Wait() }
func b8() {
	s := bytes.NewBufferString("x")
	c1 := exec.Command("a")
	c1.Stdin = s
	_ = c1.Start()
	_ = c1.Wait()
	c2 := exec.Command("b")
	c2.Stdin = s
	_ = c2.Start()
	_ = c2.Wait()
}
func c1(rc io.ReadCloser) error {
	cmd := exec.Command("cat")
	cmd.Stdin = rc
	if err := cmd.Start(); err != nil {
		_ = rc.Close()
		return err
	}
	return cmd.Wait()
}
func c2() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	defer func() { _ = cmd.Process.Kill() }()
	cmd.Stdin = in
	_ = cmd.Start()
	_ = cmd.Wait()
	_, _ = in.ReadByte()
}
func c3() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	defer func() { _ = cmd.Process.Kill() }()
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func c4() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	if err := cmd.Start(); err == nil {
		_, _ = in.ReadByte() // want "SAFE003"
	}
	_ = cmd.Wait()
}
func c5() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	if err := cmd.Start(); err != nil {
		_, _ = in.ReadByte()
		return
	}
	_ = cmd.Wait()
}
func c6() {
	b := &bytes.Buffer{}
	cmd := exec.Command("cat")
	cmd.Stdout = b
	if err := cmd.Start(); err != nil {
		b.Reset()
		return
	}
	_ = cmd.Wait()
}
func c7() {
	in := strings.NewReader("hi")
	cmd := &exec.Cmd{Path: "x", Stdin: in}
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func d1() {
	data := []byte("x")
	r := bufio.NewReader(bytes.NewReader(data))
	cmd := exec.Command("cat")
	cmd.Stdin = r
	_ = cmd.Start()
	data[0]++ // want "SAFE003"
	_ = cmd.Wait()
}
func d2() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	f := func() { _, _ = in.ReadByte() }
	_ = cmd.Start()
	f() // want "SAFE003"
	_ = cmd.Wait()
}
func d3() {
	var in *strings.Reader
	if len(os.Args) > 1 {
		in = strings.NewReader("a")
	} else {
		in = strings.NewReader("b")
	}
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func d4(args []string) {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat", args...)
	cmd.Stdin = in
	_ = cmd.Start()
	println(args[0])
	_ = cmd.Wait()
}
func d5() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	out, _ := cmd.StdoutPipe()
	_ = cmd.Start()
	_, _ = io.ReadAll(out)
	_ = cmd.Wait()
}
func d6() {
	in := strings.NewReader("hi")
	var b bytes.Buffer
	cmd := exec.Command("cat")
	cmd.Stdin = io.TeeReader(in, &b)
	_ = cmd.Start()
	b.Reset() // want "SAFE003"
	_ = cmd.Wait()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "execstreams")
}
