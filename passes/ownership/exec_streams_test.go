package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestExecStreams: Start of an exec.Cmd lends what Stdout and Stderr are set to to its goroutines until Wait
// returns, and a plain reader that Stdin is set to. An end of an io.Pipe is safe to use meanwhile, and a Start
// that fails starts none. Of the reader only a method called directly counts, where it is plain that Start
// succeeded and nothing else has the command, which may be what waits for it.
func TestExecStreams(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"execstreams/execstreams.go": `package execstreams

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func sa1() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func sa2() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_ = cmd.Wait()
	_, _ = in.ReadByte()
}
func sa3() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Run()
	_, _ = in.ReadByte()
}
func sa4() {
	pr, pw := io.Pipe()
	cmd := exec.Command("cat")
	cmd.Stdin = pr
	_ = cmd.Start()
	_, _ = pw.Write(nil)
	_ = pw.Close()
	_ = cmd.Wait()
}
func sa5() {
	pr, pw := io.Pipe()
	cmd := exec.Command("cat")
	cmd.Stdout = pw
	_ = cmd.Start()
	s := bufio.NewScanner(pr)
	for s.Scan() {
	}
	_ = cmd.Wait()
}
func sa6() {
	f, _ := os.Open("x")
	cmd := exec.Command("cat")
	cmd.Stdin = f
	_ = cmd.Start()
	_ = f.Close()
	_ = cmd.Wait()
}
func sa8(c net.Conn) {
	cmd := exec.Command("cat")
	cmd.Stdout = c
	_ = cmd.Start()
	_ = c.Close()
	_ = cmd.Wait()
}
func sb2() {
	var b bytes.Buffer
	b.WriteString("x")
	cmd := exec.Command("cat")
	cmd.Stdin = &b
	_ = cmd.Start()
	b.WriteString("y") // want "SAFE003"
	_ = cmd.Wait()
}
func sb5() error {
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
func sb7(r io.Reader) { cmd := exec.Command("cat"); cmd.Stdin = r; _ = cmd.Start(); _ = cmd.Wait() }
func sb8() {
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
func sc1(rc io.ReadCloser) error {
	cmd := exec.Command("cat")
	cmd.Stdin = rc
	if err := cmd.Start(); err != nil {
		_ = rc.Close()
		return err
	}
	return cmd.Wait()
}
func sc2() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	defer func() { _ = cmd.Process.Kill() }()
	cmd.Stdin = in
	_ = cmd.Start()
	_ = cmd.Wait()
	_, _ = in.ReadByte()
}
func sc4() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	if err := cmd.Start(); err == nil {
		_, _ = in.ReadByte() // want "SAFE003"
	}
	_ = cmd.Wait()
}
func sc5() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	if err := cmd.Start(); err != nil {
		_, _ = in.ReadByte()
		return
	}
	_ = cmd.Wait()
}
func sc6() {
	b := &bytes.Buffer{}
	cmd := exec.Command("cat")
	cmd.Stdout = b
	if err := cmd.Start(); err != nil {
		b.Reset()
		return
	}
	_ = cmd.Wait()
}
func sc7() {
	in := strings.NewReader("hi")
	cmd := &exec.Cmd{Path: "x", Stdin: in}
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func sd3() {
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
func sd4(args []string) {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat", args...)
	cmd.Stdin = in
	_ = cmd.Start()
	println(args[0])
	_ = cmd.Wait()
}
func sd5() {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	out, _ := cmd.StdoutPipe()
	_ = cmd.Start()
	_, _ = io.ReadAll(out)
	_ = cmd.Wait()
}

type prog struct {
	r  io.Reader
	n  atomic.Int64
	mu sync.Mutex
	m  int
}

func (p *prog) Read(b []byte) (int, error) { // want Read:"ownership summary"
	n, err := p.r.Read(b)
	p.n.Add(int64(n))
	p.mu.Lock()
	p.m += n
	p.mu.Unlock()
	return n, err
}
func (p *prog) N() int { p.mu.Lock(); defer p.mu.Unlock(); return p.m } // want N:"ownership summary"

type app struct {
	cmd *exec.Cmd
	in  *bytes.Buffer
}

func wait(c *exec.Cmd) error { return c.Wait() }

func ta1(payload []byte) {
	cmd := exec.Command("cat")
	cmd.Stdin = bytes.NewReader(payload)
	_ = cmd.Start()
	log.Printf("%d bytes", len(payload))
	_ = cmd.Wait()
}
func ta2(payload string) {
	cmd := exec.Command("cat")
	cmd.Stdin = strings.NewReader(payload)
	_ = cmd.Start()
	log.Print(payload)
	_ = cmd.Wait()
}
func ta3(payload []byte) {
	cmd := exec.Command("cat")
	cmd.Stdin = bytes.NewReader(payload)
	_ = cmd.Start()
	log.Print(string(payload))
	_ = cmd.Wait()
}
func ta4(r io.Reader) {
	p := &prog{r: r}
	cmd := exec.Command("cat")
	cmd.Stdin = p
	_ = cmd.Start()
	log.Print(p.n.Load())
	log.Print(p.N())
	_ = cmd.Wait()
}
func ta5() {
	in := bytes.NewBufferString("x")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_ = wait(cmd)
	in.Reset()
}
func (a *app) ta9() {
	a.in = &bytes.Buffer{}
	a.cmd = exec.Command("cat")
	a.cmd.Stdin = a.in
	_ = a.cmd.Start()
	_ = a.cmd.Wait()
	a.in.Reset()
}
func tb2() {
	in := bytes.NewBufferString("x")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	a := app{cmd: cmd}
	_ = cmd.Start()
	_ = a.cmd.Wait()
	in.Reset()
}
func tb3() {
	in := bufio.NewReader(strings.NewReader("x"))
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadByte() // want "SAFE003"
	_ = cmd.Wait()
}
func tb4() {
	in := bytes.NewBufferString("x")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	_ = cmd.Start()
	log.Print(in.Len()) // want "SAFE003"
	_ = cmd.Wait()
}
func tb5(data []byte) {
	for i := 0; i < len(data); i += 9 {
		cmd := exec.Command("cat")
		cmd.Stdin = bytes.NewReader(data[i:])
		_ = cmd.Start()
		_ = cmd.Wait()
	}
}
func tb6(data []byte) {
	var cs []*exec.Cmd
	for i := 0; i < len(data); i += 9 {
		cmd := exec.Command("cat")
		cmd.Stdin = bytes.NewReader(data[i:])
		_ = cmd.Start()
		cs = append(cs, cmd)
	}
	for _, c := range cs {
		_ = c.Wait()
	}
}
func tb7() {
	in := &bytes.Buffer{}
	cmd := exec.Command("cat")
	cmd.Stdin = in
	if err := cmd.Start(); err != nil {
		log.Fatal(err)
	}
	in.WriteString("x") // want "SAFE003"
	_ = cmd.Wait()
}

func ra1() {
	in := strings.NewReader("x")
	cmd := exec.Command("a")
	cmd.Stdin = in
	_ = cmd.Start()
	log.Print(in.Size())
	_ = cmd.Wait()
}
func ra2() {
	in := bufio.NewReader(strings.NewReader("x"))
	cmd := exec.Command("a")
	cmd.Stdin = in
	_ = cmd.Start()
	log.Print(in.Size())
	_ = cmd.Wait()
}
func rat1(b []byte) {
	in := strings.NewReader("x")
	cmd := exec.Command("a")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadAt(b, 0)
	_ = cmd.Wait()
}
func rat2(b []byte) {
	in := bytes.NewReader([]byte("x"))
	cmd := exec.Command("a")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadAt(b, 0)
	_ = cmd.Wait()
}
func rat3(b []byte) {
	in := bytes.NewReader([]byte("x"))
	cmd := exec.Command("a")
	cmd.Stdin = in
	_ = cmd.Start()
	_, _ = in.ReadAt(b, 0)
	log.Print(in.Len()) // want "SAFE003"
	_ = cmd.Wait()
}
func ra3(names []string) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("c: %w", err)
		}
	}()
	in := bytes.NewReader(nil)
	for _, n := range names {
		cmd := exec.Command(n)
		cmd.Stdin = in
		if err = cmd.Start(); err != nil {
			continue
		}
		return cmd.Wait()
	}
	return err
}
func ra4() (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("c: %w", err)
		}
	}()
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	if err = cmd.Start(); err != nil {
		_, _ = in.Seek(0, 0)
		log.Print(in.Len())
		return err
	}
	return cmd.Wait()
}
func ra6(t *testing.T) error {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	if err := cmd.Start(); err != nil {
		return err
	}
	t.Cleanup(func() { log.Print(in.Len()) })
	return cmd.Wait()
}
func ra7() {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	_ = cmd.Start()
	if in != nil {
		log.Print("in")
	}
	_ = cmd.Wait()
}
func ra8() {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err := cmd.Start()
	if errors.Is(err, exec.ErrNotFound) {
		log.Print(in.Len())
		return
	}
	if err != nil {
		return
	}
	_ = cmd.Wait()
}
func ra9() {
	var in bytes.Buffer
	f := func() { in.Reset() }
	cmd := exec.Command("n")
	cmd.Stdin = &in
	_ = cmd.Start()
	_ = cmd.Wait()
	f()
}
func rb1() (err error) {
	defer func() { err = nil }()
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	if err = cmd.Start(); err != nil {
		return err
	}
	log.Print(in.Len())
	return cmd.Wait()
}
func rb2() {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err := cmd.Start()
	if err == nil {
		log.Print(in.Len()) // want "SAFE003"
		_ = cmd.Wait()
	}
}
func rb3() {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err := cmd.Start()
	if err := check(err); err {
		log.Print(in.Len())
		return
	}
	_ = cmd.Wait()
}
func check(e error) bool { return e != nil }
func rb4() {
	var in bytes.Buffer
	cmd := exec.Command("n")
	cmd.Stdin = &in
	if cmd.Start() != nil {
		return
	}
	in.WriteString("x") // want "SAFE003"
	_ = cmd.Wait()
}

func busy(e error) bool { return e != nil && strings.Contains(e.Error(), "busy") }

func ud1(t *testing.T, want error) {
	var out bytes.Buffer
	cmd := exec.Command("n")
	cmd.Stdout = &out
	err := cmd.Start()
	if !errors.Is(err, want) {
		t.Fatal()
	}
	log.Print(out.String()) // want "SAFE003"
	_ = cmd.Wait()
}
func ud2() error {
	in := bytes.NewReader(nil)
	for i := 0; ; i++ {
		cmd := exec.Command("n")
		cmd.Stdin = in
		err := cmd.Start()
		if busy(err) && i < 5 {
			_, _ = in.Seek(0, io.SeekStart)
			continue
		}
		if err != nil {
			return err
		}
		return cmd.Wait()
	}
}
func ud3() error {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err := cmd.Start()
	if os.IsNotExist(err) {
		log.Print(in.Len())
		return nil
	}
	if err != nil {
		return err
	}
	return cmd.Wait()
}
func ud4() error {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err := cmd.Start()
	if e, ok := errors.AsType[*fs.PathError](err); ok {
		log.Print(in.Len(), e)
		return nil
	}
	if err != nil {
		return err
	}
	return cmd.Wait()
}
func ud5() (err error) {
	defer func() { log.Print(err) }()
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err = cmd.Start()
	if err == nil {
		log.Print("up")
	}
	if err != nil {
		log.Print(in.Len())
		return err
	}
	return cmd.Wait()
}
func ud6() error {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	err := cmd.Start()
	if err != nil {
		log.Print("no", err)
	}
	if err != nil {
		log.Print(in.Len())
		return err
	}
	return cmd.Wait()
}
func ud7() error {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	if err := cmd.Start(); err != nil {
		log.Print(in.Len(), busy(err))
		return err
	}
	log.Print(in.Len()) // want "SAFE003"
	return cmd.Wait()
}
func ud8() {
	var out bytes.Buffer
	cmd := exec.Command("n")
	cmd.Stdout = &out
	err := cmd.Start()
	if errors.Is(err, exec.ErrNotFound) {
		log.Print(out.Len())
		return
	}
	_ = cmd.Wait()
}
func ud9() (err error) {
	defer func() { log.Print(err) }()
	var out bytes.Buffer
	cmd := exec.Command("n")
	cmd.Stdout = &out
	if err = cmd.Start(); err != nil {
		log.Print(out.Len())
		return err
	}
	return cmd.Wait()
}
func ue1() (err error) {
	reset := func() { err = errors.New("x") }
	var out bytes.Buffer
	cmd := exec.Command("n")
	cmd.Stdout = &out
	err = cmd.Start()
	reset()
	if err != nil {
		log.Print(out.Len()) // want "SAFE003"
	}
	return cmd.Wait()
}
func ue2() {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	_ = cmd.Start()
	if cmd.Process == nil {
		log.Print(in.Len())
		return
	}
	_ = cmd.Wait()
}
func ue3() {
	in := bytes.NewReader(nil)
	cmd := exec.Command("n")
	cmd.Stdin = in
	if cmd.Start() != nil {
		return
	}
	log.Print(in.Len(), cmd.Process.Pid) // want "SAFE003"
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
