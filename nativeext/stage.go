package nativeext

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const pendingCleanupSuffix = ".cleanup"

type stagedArtifact struct {
	stagedPath string
	stageDir   string
	sha256     string
}

func (h *Host) initStagingDir() {
	if h.opts.StagingDir == "" {
		return
	}
	abs, err := filepath.Abs(h.opts.StagingDir)
	if err != nil {
		return
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return
	}
	if err := validateStagingDir(abs, fi); err != nil {
		return
	}
	sweepPendingCleanup(abs)
}

func (h *Host) ensureStagingRoot() (string, error) {
	h.stageMu.Lock()
	defer h.stageMu.Unlock()
	if h.stageRootReady {
		return h.stageRoot, nil
	}
	if h.opts.StagingDir != "" {
		root, err := filepath.Abs(h.opts.StagingDir)
		if err != nil {
			return "", fmt.Errorf("nativeext: resolve staging dir: %w", err)
		}
		fi, err := os.Lstat(root)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.MkdirAll(root, 0o700); mkErr != nil {
				return "", fmt.Errorf("nativeext: create staging dir %s: %w", root, mkErr)
			}
			_ = os.Chmod(root, 0o700)
			fi, err = os.Lstat(root)
		}
		if err != nil {
			return "", fmt.Errorf("nativeext: stat staging dir %s: %w", root, err)
		}
		if err := validateStagingDir(root, fi); err != nil {
			return "", fmt.Errorf("nativeext: unsafe staging dir %s: %w", root, err)
		}
		sweepPendingCleanup(root)
		h.stageRoot = root
		h.stageRootEphemeral = false
		h.stageRootReady = true
		return root, nil
	}

	root, err := os.MkdirTemp("", "nsgo-nativeext-stage-*")
	if err != nil {
		return "", fmt.Errorf("nativeext: create private staging dir: %w", err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return "", fmt.Errorf("nativeext: chmod private staging dir: %w", err)
	}
	h.stageRoot = root
	h.stageRootEphemeral = true
	h.stageRootReady = true
	return root, nil
}

func (h *Host) stageAndVerify(ctx context.Context, spec loadSpec) (*stagedArtifact, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	verifier := spec.verifier
	if verifier == nil {
		verifier = h.opts.Verifier
	}
	if !spec.allowUnver {
		if h.opts.RequireVerifier && verifier == nil {
			return nil, &IntegrityError{
				Path:  spec.binaryPath,
				Cause: errors.New("Verifier is required by host policy before loading native code"),
			}
		}
		if spec.sha256 == "" && verifier == nil {
			return nil, &IntegrityError{
				Path:  spec.binaryPath,
				Cause: errors.New("sha256 digest or Verifier is required before loading native code"),
			}
		}
	}

	var wantNorm string
	var wantBytes []byte
	if spec.sha256 != "" {
		var err error
		wantNorm, err = normalizeSHA256Hex(spec.sha256)
		if err != nil {
			return nil, &IntegrityError{Path: spec.binaryPath, Expected: spec.sha256, Cause: err}
		}
		wantBytes, err = hex.DecodeString(wantNorm)
		if err != nil {
			return nil, &IntegrityError{Path: spec.binaryPath, Expected: spec.sha256, Cause: err}
		}
	}

	root, err := h.ensureStagingRoot()
	if err != nil {
		return nil, &IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err}
	}

	base := filepath.Base(spec.binaryPath)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return nil, &IntegrityError{
			Path:     spec.binaryPath,
			Expected: wantNorm,
			Cause:    fmt.Errorf("invalid binary file name %q", base),
		}
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, &IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err}
	}
	seq := h.stageSeq.Add(1)
	perLoadDir := filepath.Join(root, fmt.Sprintf("mod-%d-%s", seq, hex.EncodeToString(rnd[:])))
	if err := os.Mkdir(perLoadDir, 0o700); err != nil {
		return nil, &IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err}
	}
	stagedPath := filepath.Join(perLoadDir, base)

	abort := func(retErr error) (*stagedArtifact, error) {
		_ = removeStagedDirImmediate(perLoadDir)
		return nil, retErr
	}

	src, err := openSourceNoFollow(spec.binaryPath)
	if err != nil {
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err})
	}

	dst, err := os.OpenFile(stagedPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = src.Close()
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err})
	}

	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(dst, hasher), src)
	srcCloseErr := src.Close()
	if copyErr != nil {
		_ = dst.Close()
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: copyErr})
	}
	if srcCloseErr != nil {
		_ = dst.Close()
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: srcCloseErr})
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err})
	}
	if err := dst.Close(); err != nil {
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err})
	}

	if err := lockdownStagedEntry(perLoadDir, stagedPath); err != nil {
		return abort(&IntegrityError{Path: spec.binaryPath, Expected: wantNorm, Cause: err})
	}

	actualBytes := hasher.Sum(nil)
	actualSHA := hex.EncodeToString(actualBytes)
	if len(wantBytes) > 0 && subtle.ConstantTimeCompare(actualBytes, wantBytes) != 1 {
		return abort(&IntegrityError{
			Path:     spec.binaryPath,
			Expected: wantNorm,
			Actual:   actualSHA,
		})
	}

	if verifier != nil {
		info := VerificationInfo{
			Manifest:   spec.manifest,
			Target:     spec.target,
			Format:     spec.format,
			Path:       stagedPath,
			SourcePath: spec.binaryPath,
			SHA256:     actualSHA,
			Signature:  spec.signature,
		}
		if err := verifier(ctx, info); err != nil {
			return abort(&IntegrityError{Path: spec.binaryPath, Actual: actualSHA, Cause: err})
		}
	}

	return &stagedArtifact{
		stagedPath: stagedPath,
		stageDir:   perLoadDir,
		sha256:     actualSHA,
	}, nil
}

func removeStagedDirImmediate(dirPath string) error {
	if dirPath == "" {
		return nil
	}
	_ = os.Chmod(dirPath, 0o700)
	if entries, err := os.ReadDir(dirPath); err == nil {
		for _, entry := range entries {
			p := filepath.Join(dirPath, entry.Name())
			if entry.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
		}
	}
	err := os.RemoveAll(dirPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func cleanupStagedDir(dirPath string, deferOnFailure bool) {
	if dirPath == "" {
		return
	}
	err := removeStagedDirImmediate(dirPath)
	if err == nil {
		_ = os.Remove(dirPath + pendingCleanupSuffix)
		return
	}
	if deferOnFailure {
		// On Windows, a resident DLL stays locked until process exit. Leave a
		// sibling marker so the next host startup using the same StagingDir
		// removes it once the OS releases the file lock.
		_ = os.WriteFile(dirPath+pendingCleanupSuffix, []byte("pending\n"), 0o600)
	}
}

func sweepPendingCleanup(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		target, ok := strings.CutSuffix(name, pendingCleanupSuffix)
		if !ok {
			continue
		}
		markerPath := filepath.Join(root, name)
		targetDir := filepath.Join(root, target)
		if err := removeStagedDirImmediate(targetDir); err == nil {
			_ = os.Remove(markerPath)
		}
	}
}

func (h *Host) cleanupStagingRoot() {
	h.stageMu.Lock()
	defer h.stageMu.Unlock()
	if !h.stageRootReady {
		return
	}
	root := h.stageRoot
	if h.stageRootEphemeral {
		if entries, err := os.ReadDir(root); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					_ = removeStagedDirImmediate(filepath.Join(root, entry.Name()))
				}
			}
		}
		_ = os.RemoveAll(root)
		h.stageRoot = ""
		h.stageRootReady = false
		h.stageRootEphemeral = false
		return
	}
	sweepPendingCleanup(root)
}
