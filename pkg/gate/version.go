package gate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

const gateFingerprintVersion = "gosree-gate-v1"

// ComputeGateFingerprint hashes the gate format version, the gate binary,
// the resolved external checker binary (or "in-process"), and the active policy config.
func ComputeGateFingerprint(selfBin, toolBin string, pol *Policy) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "version=%s\n", gateFingerprintVersion)

	if selfBin != "" {
		selfHash, err := hashFileSHA256(selfBin)
		if err != nil {
			return "", fmt.Errorf("failed to hash gate binary %q: %w", selfBin, err)
		}
		fmt.Fprintf(h, "gate=%s\n", selfHash)
	} else {
		fmt.Fprintf(h, "gate=unknown\n")
	}

	if toolBin != "" {
		toolHash, err := hashFileSHA256(toolBin)
		if err != nil {
			return "", fmt.Errorf("failed to hash checker binary %q: %w", toolBin, err)
		}
		fmt.Fprintf(h, "gosree=%s\n", toolHash)
	} else {
		fmt.Fprintf(h, "gosree=in-process\n")
	}

	fmt.Fprintf(h, "policy=%s\n", pol.CanonicalString())
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16]), nil
}

// attestFingerprint keys cgo attestations. It covers the gate binary only: cmd/go runs cgo in
// $GOROOT/src/<pkg> but compile in the user's directory, so a relative GOSREE_GATE_POLICY or
// GOSREE_BIN would give the two steps different keys. Neither setting affects what an attestation
// states, which is that this gate saw cgo generate the file from GOROOT sources.
func attestFingerprint() string {
	selfBin, err := os.Executable()
	if err != nil {
		return ""
	}
	fp, err := ComputeGateFingerprint(selfBin, "", DefaultPolicy())
	if err != nil {
		return ""
	}
	return fp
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

// SaltVersionOutput salts the stdout of `compile -V` / `compile -V=full` with
// the gate fingerprint so cmd/go computes distinct ActionIDs for gated builds.
//
// For release toolchains, cmd/go uses the entire trimmed version line as toolID,
// so we append `gosree-gate=<fingerprint>`.
// For devel toolchains, cmd/go requires the final whitespace-delimited field to
// begin with `buildID=` and extracts the trailing contentID segment after the
// last `/`; we fold the fingerprint into that contentID segment.
func SaltVersionOutput(raw, fingerprint string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("empty compiler version output")
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 3 || fields[1] != "version" {
		return "", fmt.Errorf("unexpected compiler version output: %q", trimmed)
	}

	if strings.Contains(fields[2], "devel") {
		last := fields[len(fields)-1]
		if !strings.HasPrefix(last, "buildID=") {
			return "", fmt.Errorf("devel compiler version missing buildID= field: %q", trimmed)
		}
		buildIDVal := strings.TrimPrefix(last, "buildID=")
		slash := strings.LastIndexByte(buildIDVal, '/')
		var prefix, origContentID string
		if slash >= 0 {
			prefix = buildIDVal[:slash+1]
			origContentID = buildIDVal[slash+1:]
		} else {
			origContentID = buildIDVal
		}
		saltedContentID := foldContentID(origContentID, fingerprint)
		fields[len(fields)-1] = "buildID=" + prefix + saltedContentID
		return strings.Join(fields, " ") + "\n", nil
	}

	return trimmed + " gosree-gate=" + fingerprint + "\n", nil
}

func foldContentID(origContentID, fingerprint string) string {
	sum := sha256.Sum256([]byte(origContentID + "\x00gosree-gate\x00" + fingerprint))
	// RawURLEncoding never contains '/' or whitespace, keeping cmd/go's contentID() exact.
	return base64.RawURLEncoding.EncodeToString(sum[:15])
}

func handleCompileVersionQuery(cfg Config, tool string, args []string, fingerprint string) int {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = cfg.stdin()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = cfg.stderr()
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(cfg.stderr(), "%s: failed to execute %s: %v\n", cfg.name(), tool, err)
		return ExitFailed
	}

	salted, err := SaltVersionOutput(stdout.String(), fingerprint)
	if err != nil {
		fmt.Fprintf(cfg.stderr(), "%s: %v\n", cfg.name(), err)
		return ExitFailed
	}
	if _, err := io.WriteString(cfg.stdout(), salted); err != nil {
		fmt.Fprintf(cfg.stderr(), "%s: failed to write version output: %v\n", cfg.name(), err)
		return ExitFailed
	}
	return ExitClean
}
