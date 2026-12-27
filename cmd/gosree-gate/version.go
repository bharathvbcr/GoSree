package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"go/version"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/gosree/internal/pipeline"
)

const gateFingerprintVersion = "gosree-gate-v1"

// computeGateFingerprint hashes the gate format version, the gosree-gate binary,
// the resolved gosree binary (or "in-process"), and the active policy config.
func computeGateFingerprint(selfBin, gosreeBin string, pol *Policy) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "version=%s\n", gateFingerprintVersion)

	if selfBin != "" {
		selfHash, err := hashFileSHA256(selfBin)
		if err != nil {
			return "", fmt.Errorf("failed to hash gosree-gate binary %q: %w", selfBin, err)
		}
		fmt.Fprintf(h, "gate=%s\n", selfHash)
	} else {
		fmt.Fprintf(h, "gate=unknown\n")
	}

	if gosreeBin != "" {
		gosreeHash, err := hashFileSHA256(gosreeBin)
		if err != nil {
			return "", fmt.Errorf("failed to hash gosree binary %q: %w", gosreeBin, err)
		}
		fmt.Fprintf(h, "gosree=%s\n", gosreeHash)
	} else {
		fmt.Fprintf(h, "gosree=in-process\n")
	}

	fmt.Fprintf(h, "policy=%s\n", pol.CanonicalString())
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16]), nil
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

// saltVersionOutput salts the stdout of `compile -V` / `compile -V=full` with
// the gate fingerprint so cmd/go computes distinct ActionIDs for gated builds.
//
// For release toolchains, cmd/go uses the entire trimmed version line as toolID,
// so we append `gosree-gate=<fingerprint>`.
// For devel toolchains, cmd/go requires the final whitespace-delimited field to
// begin with `buildID=` and extracts the trailing contentID segment after the
// last `/`; we fold the fingerprint into that contentID segment.
func saltVersionOutput(raw, fingerprint string) (string, error) {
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

// saltCgoVersionOutput salts the stdout of `cgo -V=full`. From Go 1.28 the go command caches the
// files a cgo run generates and does not run cgo again for them, so they must never come from a run
// that this gate did not attest. The salt therefore also names the directory of the attestations by
// an ID kept in it: files attested in a directory that is gone, or not the one in use, are not
// reused. Before Go 1.28 the files are only cached as part of the compiled package.
func saltCgoVersionOutput(raw, fingerprint, attestDir string) (string, error) {
	if f := strings.Fields(raw); len(f) >= 3 && version.IsValid(f[2]) && version.Compare(version.Lang(f[2]), "go1.28") < 0 {
		return raw, nil
	}
	if fingerprint == "" {
		return "", errors.New("cannot compute the gate fingerprint")
	}
	id, err := attestDirID(attestDir)
	if err != nil {
		return "", fmt.Errorf("the directory for cgo attestations: %w", err)
	}
	return saltVersionOutput(raw, fingerprint+"-"+id)
}

// attestDirID returns the random ID of a directory for cgo attestations, giving it one if it has
// none. When two builds do that at once, one of them can use an ID that is then replaced: the next
// build runs cgo again for what that one generated.
func attestDirID(dir string) (string, error) {
	path := filepath.Join(dir, "cgo-attest", "id")
	id, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		id = []byte(rand.Text())
		err = writeFileAtomic(path, id)
	}
	if err == nil && len(id) == 0 {
		err = fmt.Errorf("%s is empty", path)
	}
	return hex.EncodeToString(id), err
}

// handleVersionQuery runs a version query of tool, prints the output that salt makes of the tool's,
// and exits.
func handleVersionQuery(tool string, args []string, salt func(raw string) (string, error)) {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = os.Stdin
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to execute %s: %v\n", tool, err)
		os.Exit(pipeline.ExitFailed)
	}

	salted, err := salt(stdout.String())
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		os.Exit(pipeline.ExitFailed)
	}
	if _, err := io.WriteString(os.Stdout, salted); err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to write version output: %v\n", err)
		os.Exit(pipeline.ExitFailed)
	}
	os.Exit(pipeline.ExitClean)
}
