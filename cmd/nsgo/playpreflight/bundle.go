package playpreflight

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	aabManifestPath        = "base/manifest/AndroidManifest.xml"
	maxBaseManifestBytes   = 4 << 20 // 4 MiB
	maxModuleManifestBytes = 1 << 20 // 1 MiB
	maxModuleManifests     = 256
	initialSOHeaderBytes   = 4096
	maxSOHeaderBytes       = 1 << 20 // 1 MiB cap if a binary has a huge program header table
	maxSOHeaderReads       = 512
	maxSigningBlockBytes   = 1 << 20 // 1 MiB
)

// ReadBundleFile opens an AAB file at path and parses its manifest, entries,
// native library ELF headers, and signing certificate.
func ReadBundleFile(filePath string) (*Bundle, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected an App Bundle file at %s", filePath)
	}
	return ReadBundle(f, info.Size())
}

// ReadBundle reads an Android App Bundle from r of length size.
func ReadBundle(r io.ReaderAt, size int64) (*Bundle, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("open App Bundle archive: %w", err)
	}

	b := &Bundle{
		Entries: make([]ZipEntry, 0, len(zr.File)),
	}

	var manifestData []byte
	var moduleManifestReads int
	var soReads int
	var sigFiles []*zip.File

	for _, f := range zr.File {
		name := f.Name
		if strings.HasSuffix(name, "/") {
			continue
		}
		b.Entries = append(b.Entries, ZipEntry{
			Path:             name,
			CompressedSize:   f.CompressedSize64,
			UncompressedSize: f.UncompressedSize64,
		})

		switch {
		case name == aabManifestPath:
			manifestData, err = readBoundedEntry(f, maxBaseManifestBytes)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", name, err)
			}
		case isNonBaseModuleManifest(name):
			if moduleManifestReads < maxModuleManifests && f.UncompressedSize64 <= maxModuleManifestBytes {
				moduleManifestReads++
				modName, _, _ := strings.Cut(name, "/")
				if data, err := readBoundedEntry(f, maxModuleManifestBytes); err == nil {
					if installTime, err := IsInstallTimeModule(data); err == nil && !installTime {
						b.DeferredModules = append(b.DeferredModules, modName)
					}
				}
			}
		case isSignatureBlockEntry(name):
			sigFiles = append(sigFiles, f)
		default:
			if abi := NativeLibABI(name); abi != "" {
				b.NativeLibCount++
				if soReads < maxSOHeaderReads {
					soReads++
					info, valid, err := readNativeLibELF(f)
					if err != nil {
						return nil, fmt.Errorf("read %s: %w", name, err)
					}
					b.NativeLibs = append(b.NativeLibs, NativeLib{
						Path:     name,
						ABI:      abi,
						ELF:      info,
						ValidELF: valid,
					})
				}
			}
		}
	}

	if manifestData == nil {
		return nil, fmt.Errorf("App Bundle is missing %s", aabManifestPath)
	}
	manifest, err := DecodeManifest(manifestData)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", aabManifestPath, err)
	}
	b.Manifest = manifest

	slices.Sort(b.DeferredModules)

	if len(sigFiles) > 0 {
		// Deterministic order if a bundle somehow has multiple signature block files.
		slices.SortFunc(sigFiles, func(a, b *zip.File) int { return strings.Compare(a.Name, b.Name) })
		var firstErr error
		for _, sf := range sigFiles {
			data, err := readBoundedEntry(sf, maxSigningBlockBytes)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("read %s: %w", sf.Name, err)
				}
				continue
			}
			cert, err := ParsePKCS7Certificate(data)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("parse %s: %w", sf.Name, err)
				}
				continue
			}
			b.SigningCert = &SigningCert{
				Entry:       sf.Name,
				Subject:     cert.Subject.String(),
				Fingerprint: CertFingerprintSHA256(cert),
				NotBefore:   cert.NotBefore.UTC(),
				NotAfter:    cert.NotAfter.UTC(),
			}
			break
		}
		if b.SigningCert == nil && firstErr != nil {
			b.SigningError = firstErr.Error()
		}
	}

	return b, nil
}

func readBoundedEntry(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("entry exceeds %d bytes", limit)
	}
	return data, nil
}

func readNativeLibELF(f *zip.File) (ELFInfo, bool, error) {
	rc, err := f.Open()
	if err != nil {
		return ELFInfo{}, false, err
	}
	defer rc.Close()

	buf := make([]byte, initialSOHeaderBytes)
	n, err := io.ReadFull(rc, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return ELFInfo{}, false, err
	}
	buf = buf[:n]

	// If the program header table extends past the initial 4 KiB window, read just
	// enough additional bytes (capped at maxSOHeaderBytes) to inspect every PT_LOAD.
	if end, ok := elfProgramHeaderEnd(buf); ok && end > uint64(len(buf)) {
		target := min(end, uint64(maxSOHeaderBytes))
		extra := make([]byte, int(target)-len(buf))
		m, err := io.ReadFull(rc, extra)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return ELFInfo{}, false, err
		}
		buf = append(buf, extra[:m]...)
	}

	info, ok := CheckELFAlignment(buf)
	return info, ok, nil
}

func isNonBaseModuleManifest(name string) bool {
	if name == aabManifestPath {
		return false
	}
	mod, rest, ok := strings.Cut(name, "/")
	return ok && mod != "" && mod != "base" && rest == "manifest/AndroidManifest.xml"
}

func isSignatureBlockEntry(name string) bool {
	rest, ok := strings.CutPrefix(name, "META-INF/")
	if !ok {
		return false
	}
	if strings.Contains(rest, "/") {
		return false
	}
	switch strings.ToUpper(path.Ext(rest)) {
	case ".RSA", ".DSA", ".EC":
		return true
	}
	return false
}

// NativeLibABI extracts the ABI directory from a bundle entry path matching
// `lib/<abi>/<name>.so` or `<module>/lib/<abi>/<name>.so`.
func NativeLibABI(entryPath string) string {
	if !strings.HasSuffix(entryPath, ".so") {
		return ""
	}
	parts := strings.Split(entryPath, "/")
	switch len(parts) {
	case 3:
		if parts[0] == "lib" && parts[1] != "" && parts[2] != ".so" {
			return parts[1]
		}
	case 4:
		if parts[0] != "" && parts[1] == "lib" && parts[2] != "" && parts[3] != ".so" {
			return parts[2]
		}
	}
	return ""
}

func isBundleMetadata(entryPath string) bool {
	return strings.HasPrefix(entryPath, "BUNDLE-METADATA/") ||
		strings.HasPrefix(entryPath, "META-INF/") ||
		entryPath == "BundleConfig.pb"
}

// FirstInstallEntries returns the bundle entries delivered to a device on first install,
// omitting bundle metadata and deferred (on-demand / fast-follow) modules.
func FirstInstallEntries(entries []ZipEntry, deferredModules []string) []ZipEntry {
	deferred := make(map[string]bool, len(deferredModules))
	for _, m := range deferredModules {
		deferred[m] = true
	}
	out := make([]ZipEntry, 0, len(entries))
	for _, e := range entries {
		if isBundleMetadata(e.Path) {
			continue
		}
		mod, _, _ := strings.Cut(e.Path, "/")
		if deferred[mod] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// LargestABI returns the ABI with the largest total uncompressed native library size.
func LargestABI(entries []ZipEntry) (abi string, total uint64) {
	perABI := map[string]uint64{}
	for _, e := range entries {
		if a := NativeLibABI(e.Path); a != "" {
			perABI[a] += e.UncompressedSize
		}
	}
	for a, bytes := range perABI {
		if bytes > total || (bytes == total && a < abi) {
			abi = a
			total = bytes
		}
	}
	return abi, total
}
