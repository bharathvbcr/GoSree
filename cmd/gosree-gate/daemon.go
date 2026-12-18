package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

type daemonConfig struct {
	socketPath  string
	lockPath    string
	cacheDir    string
	fingerprint string
	idleTimeout time.Duration
}

type analysisDaemon struct {
	cfg    daemonConfig
	engine *daemonEngine

	ln net.Listener

	mu           sync.Mutex
	inFlight     int
	lastActivity time.Time
	stopping     bool

	wg           sync.WaitGroup
	packagesSeen atomic.Int64
}

func runDaemonCommand(args []string) int {
	fs := flag.NewFlagSet("gosree-gate --daemon", flag.ContinueOnError)
	var cfg daemonConfig
	var idleStr string
	fs.StringVar(&cfg.socketPath, "socket", "", "Unix domain socket path")
	fs.StringVar(&cfg.lockPath, "lock", "", "Startup/shutdown coordination lock file path")
	fs.StringVar(&cfg.cacheDir, "cache-dir", "", "Directory for persisted fact summaries")
	fs.StringVar(&cfg.fingerprint, "fingerprint", "", "Gate fingerprint")
	fs.StringVar(&idleStr, "idle-timeout", defaultIdleTimeout.String(), "Idle shutdown timeout")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate daemon: %v\n", err)
		return exitUsage
	}
	if cfg.socketPath == "" {
		fmt.Fprintln(os.Stderr, "gosree-gate daemon: --socket is required")
		return exitUsage
	}
	d, err := time.ParseDuration(idleStr)
	if err != nil || d <= 0 {
		d = defaultIdleTimeout
	}
	cfg.idleTimeout = d

	srv, err := startAnalysisDaemon(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate daemon: %v\n", err)
		return exitFailed
	}

	if err := srv.Serve(); err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate daemon: %v\n", err)
		return exitFailed
	}
	return exitClean
}

func startAnalysisDaemon(cfg daemonConfig) (*analysisDaemon, error) {
	_ = os.Remove(cfg.socketPath)
	ln, err := net.Listen("unix", cfg.socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", cfg.socketPath, err)
	}
	if err := os.Chmod(cfg.socketPath, 0o600); err != nil {
		ln.Close()
		_ = os.Remove(cfg.socketPath)
		return nil, fmt.Errorf("chmod 0600 %s: %w", cfg.socketPath, err)
	}

	return &analysisDaemon{
		cfg:          cfg,
		engine:       newDaemonEngine(cfg.cacheDir),
		ln:           ln,
		lastActivity: time.Now(),
	}, nil
}

func (d *analysisDaemon) Serve() error {
	defer func() {
		_ = gusseterr.Close()
		_ = os.Remove(d.cfg.socketPath)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	stopIdle := make(chan struct{})
	defer close(stopIdle)

	go d.idleWatcher(stopIdle, sigCh)

	for {
		conn, err := d.ln.Accept()
		if err != nil {
			if d.isStopping() || errors.Is(err, net.ErrClosed) {
				break
			}
			// Transient accept error; back off briefly.
			time.Sleep(5 * time.Millisecond)
			continue
		}
		d.beginRequest()
		d.wg.Add(1)
		go func(c net.Conn) {
			defer d.wg.Done()
			defer d.endRequest()
			d.handleConn(c)
		}(conn)
	}

	d.wg.Wait()
	return nil
}

func (d *analysisDaemon) isStopping() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopping
}

func (d *analysisDaemon) beginRequest() {
	d.mu.Lock()
	d.inFlight++
	d.lastActivity = time.Now()
	d.mu.Unlock()
}

func (d *analysisDaemon) endRequest() {
	d.mu.Lock()
	d.inFlight--
	d.lastActivity = time.Now()
	d.mu.Unlock()
}

func (d *analysisDaemon) idleWatcher(stop <-chan struct{}, sigCh <-chan os.Signal) {
	poll := d.cfg.idleTimeout / 4
	if poll < 25*time.Millisecond {
		poll = 25 * time.Millisecond
	}
	if poll > 1*time.Second {
		poll = 1 * time.Second
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-sigCh:
			d.initiateShutdown()
			return
		case <-ticker.C:
			d.mu.Lock()
			idle := d.inFlight == 0 && time.Since(d.lastActivity) >= d.cfg.idleTimeout
			d.mu.Unlock()
			if !idle {
				continue
			}
			// Coordinate shutdown under startup lock so no client dials a dying socket.
			var lock *fileLock
			if d.cfg.lockPath != "" {
				lock, _ = acquireFileLock(d.cfg.lockPath)
			}
			d.mu.Lock()
			stillIdle := !d.stopping && d.inFlight == 0 && time.Since(d.lastActivity) >= d.cfg.idleTimeout
			if stillIdle {
				d.stopping = true
				_ = d.ln.Close()
				_ = os.Remove(d.cfg.socketPath)
			}
			d.mu.Unlock()
			if lock != nil {
				lock.Release()
			}
			if stillIdle {
				return
			}
		}
	}
}

func (d *analysisDaemon) initiateShutdown() {
	var lock *fileLock
	if d.cfg.lockPath != "" {
		lock, _ = acquireFileLock(d.cfg.lockPath)
	}
	d.mu.Lock()
	if !d.stopping {
		d.stopping = true
		_ = d.ln.Close()
		_ = os.Remove(d.cfg.socketPath)
	}
	d.mu.Unlock()
	if lock != nil {
		lock.Release()
	}
}

func (d *analysisDaemon) handleConn(conn net.Conn) {
	defer conn.Close()
	defer func() {
		if r := recover(); r != nil {
			resp := AnalyzeResponse{
				OK:        false,
				ExitCode:  exitFindings,
				Error:     fmt.Sprintf("gosree-gate daemon: internal panic: %v", r),
				DaemonPID: os.Getpid(),
			}
			_ = json.NewEncoder(conn).Encode(&resp)
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(requestTimeout))

	var req AnalyzeRequest
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		resp := AnalyzeResponse{
			OK:        false,
			ExitCode:  exitFindings,
			Error:     fmt.Sprintf("gosree-gate daemon: decode request: %v", err),
			DaemonPID: os.Getpid(),
		}
		_ = json.NewEncoder(conn).Encode(&resp)
		return
	}

	d.packagesSeen.Add(1)
	resp := d.engine.Analyze(req)
	_ = json.NewEncoder(conn).Encode(&resp)
}
