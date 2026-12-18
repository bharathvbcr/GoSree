package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	envDaemonBin = "GOSREE_GATE_DAEMON_BIN"
	// gateSchemaVersion is mixed into the fingerprint so protocol/analysis changes bust caches.
	gateSchemaVersion = "gosree-gate-v2"
)

// resolveDaemonBin returns the executable path used to launch the local analysis daemon.
// By default it is the gosree-gate binary itself (invoked with --daemon).
func resolveDaemonBin(selfBin string) (string, error) {
	if override := strings.TrimSpace(os.Getenv(envDaemonBin)); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		fi, err := os.Stat(abs)
		if err != nil || fi.IsDir() {
			return "", fmt.Errorf("%s does not point to an executable file: %s", envDaemonBin, abs)
		}
		return abs, nil
	}
	return selfBin, nil
}

// computeGateFingerprint hashes the gate binary, daemon binary, and active policy configuration
// into a deterministic hex digest used to salt compile -V=full and scope the daemon socket.
func computeGateFingerprint(gateBin, daemonBin string, policy *Policy) (string, error) {
	gateHash, err := hashFileSHA256(gateBin)
	if err != nil {
		return "", fmt.Errorf("hash gate binary %s: %w", gateBin, err)
	}
	daemonHash := gateHash
	if daemonBin != "" && daemonBin != gateBin {
		daemonHash, err = hashFileSHA256(daemonBin)
		if err != nil {
			return "", fmt.Errorf("hash daemon binary %s: %w", daemonBin, err)
		}
	}
	policyHash := DefaultPolicy().Hash()
	if policy != nil {
		policyHash = policy.Hash()
	}

	h := sha256.New()
	fmt.Fprintf(h, "schema=%s\n", gateSchemaVersion)
	fmt.Fprintf(h, "gate=%s\n", gateHash)
	fmt.Fprintf(h, "daemon=%s\n", daemonHash)
	fmt.Fprintf(h, "policy=%s\n", policyHash)
	return hex.EncodeToString(h.Sum(nil))[:24], nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// saltVersionOutput salts `compile -V=full` (or `-V`) stdout so cmd/go computes distinct
// ActionIDs for gated builds vs ungated builds.
//
// cmd/go's Builder.toolID parses version output as follows:
//   - Release toolchains (!strings.Contains(f[2], "devel")): uses the entire trimmed line.
//     We append a `gosree=<fingerprint>` token.
//   - Devel toolchains (strings.Contains(f[2], "devel") and trailing `buildID=...`):
//     uses contentID(f[len(f)-1]), i.e. the last `/`-separated segment of buildID=.
//     We fold `<fingerprint>` into that trailing content ID segment so cmd/go's validation
//     and contentID extraction both succeed and depend on the gate fingerprint.
func saltVersionOutput(raw string, fingerprint string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || fingerprint == "" {
		return raw
	}
	hasTrailingNL := strings.HasSuffix(raw, "\n")

	fields := strings.Fields(trimmed)
	if len(fields) >= 3 && strings.Contains(fields[2], "devel") && strings.HasPrefix(fields[len(fields)-1], "buildID=") {
		last := fields[len(fields)-1]
		bidVal := strings.TrimPrefix(last, "buildID=")
		prefix := ""
		contentID := bidVal
		if slash := strings.LastIndexByte(bidVal, '/'); slash >= 0 {
			prefix = bidVal[:slash+1]
			contentID = bidVal[slash+1:]
		}
		h := sha256.Sum256([]byte(contentID + "\x00" + fingerprint))
		saltedContentID := hex.EncodeToString(h[:])[:24]
		fields[len(fields)-1] = "buildID=" + prefix + saltedContentID
		out := strings.Join(fields, " ")
		if hasTrailingNL {
			return out + "\n"
		}
		return out
	}

	out := trimmed + " gosree=" + fingerprint
	if hasTrailingNL {
		return out + "\n"
	}
	return out
}
