package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	envIdleTimeout     = "GOSREE_GATE_IDLE_TIMEOUT"
	defaultIdleTimeout = 30 * time.Second
	dialTimeout        = 2 * time.Second
	requestTimeout     = 2 * time.Minute
	daemonStartTimeout = 15 * time.Second
)

// AnalyzeRequest is sent from the gosree-gate shim to the local analysis daemon.
type AnalyzeRequest struct {
	PkgPath    string            `json:"pkg_path"`
	Lang       string            `json:"lang,omitempty"`
	ActionID   string            `json:"action_id,omitempty"`
	ImportCfg  string            `json:"importcfg,omitempty"`
	ImportMap  map[string]string `json:"import_map,omitempty"`
	PkgFiles   map[string]string `json:"pkg_files,omitempty"`
	GoFiles    []string          `json:"go_files"`
	WorkDir    string            `json:"work_dir,omitempty"`
	PolicyMode PolicyMode        `json:"policy_mode"`
}

// AnalyzeResponse is returned from the local analysis daemon to the shim.
type AnalyzeResponse struct {
	OK          bool     `json:"ok"`
	ExitCode    int      `json:"exit_code"`
	Diagnostics []string `json:"diagnostics,omitempty"`
	Error       string   `json:"error,omitempty"`
	Analyzed    bool     `json:"analyzed"`
	DaemonPID   int      `json:"daemon_pid,omitempty"`
}

// daemonPaths holds the per-user, per-GOCACHE, per-fingerprint paths for daemon IPC and fact storage.
type daemonPaths struct {
	sockDir      string
	socketPath   string
	lockPath     string
	factCacheDir string
	cacheKey     string
}

func resolveGoCacheDir() string {
	if v := strings.TrimSpace(os.Getenv("GOCACHE")); v != "" {
		return v
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "go-build")
	}
	return filepath.Join(os.TempDir(), "go-build")
}

func computeDaemonPaths(fingerprint string) (daemonPaths, error) {
	goCache := resolveGoCacheDir()
	uid := os.Getuid()

	h := sha256.New()
	fmt.Fprintf(h, "uid=%d\x00gocache=%s\x00fp=%s", uid, goCache, fingerprint)
	cacheKey := hex.EncodeToString(h.Sum(nil))[:16]

	// Keep the socket path short to stay well under Unix sun_path limits (104/108 bytes).
	sockDir := filepath.Join(os.TempDir(), fmt.Sprintf("gosree-gate-%d", uid))
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		return daemonPaths{}, fmt.Errorf("create socket dir %s: %w", sockDir, err)
	}
	_ = os.Chmod(sockDir, 0o700)

	var factCacheDir string
	if goCache != "" && goCache != "off" {
		factCacheDir = filepath.Join(goCache, "gosree-facts", fingerprint[:16])
	} else {
		factCacheDir = filepath.Join(sockDir, "facts", fingerprint[:16])
	}

	return daemonPaths{
		sockDir:      sockDir,
		socketPath:   filepath.Join(sockDir, cacheKey+".sock"),
		lockPath:     filepath.Join(sockDir, cacheKey+".lock"),
		factCacheDir: factCacheDir,
		cacheKey:     cacheKey,
	}, nil
}

func parseIdleTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv(envIdleTimeout)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return defaultIdleTimeout
}

// sendAnalyzeRequest sends req to the local analysis daemon, auto-starting it if needed.
// It retries once on transient connection errors (e.g. if the daemon was exiting on idle timeout).
func sendAnalyzeRequest(daemonBin string, paths daemonPaths, fingerprint string, req AnalyzeRequest) (AnalyzeResponse, error) {
	var lastErr error
	for attempt := range 2 {
		conn, err := dialOrStartDaemon(daemonBin, paths, fingerprint)
		if err != nil {
			return AnalyzeResponse{}, err
		}
		resp, err := exchangeRequest(conn, req)
		conn.Close()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if attempt == 0 {
			time.Sleep(15 * time.Millisecond)
		}
	}
	return AnalyzeResponse{}, lastErr
}

func dialDaemon(socketPath string) (net.Conn, error) {
	return net.DialTimeout("unix", socketPath, dialTimeout)
}

func dialOrStartDaemon(daemonBin string, paths daemonPaths, fingerprint string) (net.Conn, error) {
	// Fast path: daemon is already running.
	if conn, err := dialDaemon(paths.socketPath); err == nil {
		return conn, nil
	}

	// Slow path: coordinate daemon startup with an exclusive file lock.
	lock, err := acquireFileLock(paths.lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire daemon startup lock: %w", err)
	}
	defer lock.Release()

	// Re-check after acquiring lock: another parallel compile worker may have started it.
	if conn, err := dialDaemon(paths.socketPath); err == nil {
		return conn, nil
	}

	// Remove stale socket file if present.
	_ = os.Remove(paths.socketPath)

	idle := parseIdleTimeout()
	args := []string{
		"--daemon",
		"--socket", paths.socketPath,
		"--lock", paths.lockPath,
		"--cache-dir", paths.factCacheDir,
		"--fingerprint", fingerprint,
		"--idle-timeout", idle.String(),
	}
	cmd := exec.Command(daemonBin, args...)
	cmd.Env = cleanEnv()
	// Explicitly disconnect stdin/stdout/stderr so cmd/go does not hang waiting for pipes to close.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureDetachedDaemon(cmd)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start analysis daemon %s: %w", daemonBin, err)
	}

	// Monitor unexpected early exit of the daemon child.
	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()

	deadline := time.Now().Add(daemonStartTimeout)
	backoff := 5 * time.Millisecond
	for {
		if conn, err := dialDaemon(paths.socketPath); err == nil {
			return conn, nil
		}
		select {
		case err := <-exited:
			if err != nil {
				return nil, fmt.Errorf("analysis daemon exited prematurely: %w", err)
			}
			return nil, errors.New("analysis daemon exited prematurely without serving")
		default:
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for analysis daemon on %s", paths.socketPath)
		}
		time.Sleep(backoff)
		if backoff < 50*time.Millisecond {
			backoff *= 2
		}
	}
}

func exchangeRequest(conn net.Conn, req AnalyzeRequest) (AnalyzeResponse, error) {
	if err := conn.SetDeadline(time.Now().Add(requestTimeout)); err != nil {
		return AnalyzeResponse{}, err
	}
	if err := json.NewEncoder(conn).Encode(&req); err != nil {
		return AnalyzeResponse{}, fmt.Errorf("encode request: %w", err)
	}
	var resp AnalyzeResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return AnalyzeResponse{}, fmt.Errorf("decode response: %w", err)
	}
	return resp, nil
}
