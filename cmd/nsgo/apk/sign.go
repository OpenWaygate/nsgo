package apk

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"
)

// Key is the identity an APK is signed with.
type Key struct {
	Private *rsa.PrivateKey
	Cert    *x509.Certificate
}

// NewKey makes a self-signed signing identity, as a debug keystore holds.
func NewKey() (*Key, error) {
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Android Debug", Organization: []string{"Android"}, Country: []string{"US"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(100, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &private.PublicKey, private)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Key{Private: private, Cert: cert}, nil
}

// The APK Signature Scheme v2 records, from
// source.android.com/docs/security/features/apksigning/v2.
const (
	signingBlockID = 0x7109871a
	// ChannelBlockID is NSGo's APK Signing Block ID ("NSGC") carrying the UTF-8
	// distribution channel name (as Walle and VasDolly do) without invalidating
	// the APK Signature Scheme v2 signature.
	ChannelBlockID = 0x4e534743
	rsaPKCS1SHA256 = 0x0103
	blockMagic     = "APK Sig Block 42"
	// Content is hashed in 1 MiB chunks, one digest per chunk.
	chunkSize            = 1 << 20
	maxSigningBlockBytes = 16 << 20
)

// signWithChannel inserts an APK Signing Block holding a v2 signature before
// the central directory. The digests cover the file as if the end of
// directory record named the block's start; the record written for other
// ZIP readers names the directory's real position instead.
func signWithChannel(zip []byte, key *Key, channel string) ([]byte, error) {
	if channel != "" {
		if err := validateChannelName(channel); err != nil {
			return nil, err
		}
	}
	eocd, err := findEndOfDirectory(zip)
	if err != nil {
		return nil, err
	}
	cdOffset := int(binary.LittleEndian.Uint32(zip[eocd+16:]))
	cdSize := int(binary.LittleEndian.Uint32(zip[eocd+12:]))
	if cdOffset+cdSize != eocd {
		return nil, fmt.Errorf("sign: central directory %d+%d does not end at the end of directory record %d", cdOffset, cdSize, eocd)
	}

	digest := contentDigest(zip[:cdOffset], zip[cdOffset:eocd], zip[eocd:])
	signedData := join(
		// Digests: a sequence of pairs of algorithm and length-prefixed
		// digest.
		lenBytes(lenBytes(join(uint32Bytes(rsaPKCS1SHA256), lenBytes(digest)))),
		// Certificates: a sequence of length-prefixed certificates.
		lenBytes(lenBytes(key.Cert.Raw)),
		// Additional attributes: none.
		lenBytes(nil),
	)
	hash := sha256.Sum256(signedData)
	signature, err := rsa.SignPKCS1v15(rand.Reader, key.Private, crypto.SHA256, hash[:])
	if err != nil {
		return nil, err
	}
	public, err := x509.MarshalPKIXPublicKey(&key.Private.PublicKey)
	if err != nil {
		return nil, err
	}
	signer := join(
		lenBytes(signedData),
		// The signatures, one sequence of algorithm and signature.
		lenBytes(lenBytes(join(uint32Bytes(rsaPKCS1SHA256), lenBytes(signature)))),
		lenBytes(public),
	)
	// The v2 block is a length-prefixed sequence of length-prefixed signers.
	value := lenBytes(lenBytes(signer))

	pairs := signingBlockPair(signingBlockID, value)
	if channel != "" {
		pairs = append(pairs, signingBlockPair(ChannelBlockID, []byte(channel))...)
	}
	block := buildSigningBlock(pairs)

	out := make([]byte, 0, len(zip)+len(block))
	out = append(out, zip[:cdOffset]...)
	out = append(out, block...)
	out = append(out, zip[cdOffset:]...)
	// The digests cover the end of directory record with the directory's
	// offset naming the block; the file itself names the directory's real
	// position, so other ZIP readers find it.
	eocd += len(block)
	binary.LittleEndian.PutUint32(out[eocd+16:], uint32(cdOffset+len(block)))
	return out, nil
}

func signingBlockPair(id uint32, value []byte) []byte {
	return join(uint64Bytes(uint64(4+len(value))), uint32Bytes(id), value)
}

func buildSigningBlock(pairs []byte) []byte {
	size := uint64(len(pairs) + 8 + len(blockMagic))
	return join(uint64Bytes(size), pairs, uint64Bytes(size), []byte(blockMagic))
}

func validateChannelName(channel string) error {
	if channel == "" {
		return errors.New("apk channel: name is empty")
	}
	if len(channel) > 256 || !utf8.ValidString(channel) || strings.ContainsAny(channel, "\x00\r\n") {
		return fmt.Errorf("apk channel: invalid channel name %q", channel)
	}
	return nil
}

// StampChannel inserts or replaces NSGo's ChannelBlockID entry inside a
// v2-signed APK's Signing Block without invalidating the v2 signature.
func StampChannel(signedAPK []byte, channel string) ([]byte, error) {
	if err := validateChannelName(channel); err != nil {
		return nil, err
	}
	eocd, err := findEndOfDirectory(signedAPK)
	if err != nil {
		return nil, err
	}
	cdOffset := int(binary.LittleEndian.Uint32(signedAPK[eocd+16:]))
	cdSize := int(binary.LittleEndian.Uint32(signedAPK[eocd+12:]))
	if cdOffset+cdSize != eocd {
		return nil, fmt.Errorf("stamp channel: central directory %d+%d does not end at end of directory record %d", cdOffset, cdSize, eocd)
	}
	if cdOffset < 32 || string(signedAPK[cdOffset-16:cdOffset]) != blockMagic {
		return nil, errors.New("stamp channel: APK has no APK Signing Block")
	}
	footerSize := binary.LittleEndian.Uint64(signedAPK[cdOffset-24 : cdOffset-16])
	if footerSize < 24 || footerSize > maxSigningBlockBytes || int(footerSize)+8 > cdOffset {
		return nil, errors.New("stamp channel: invalid APK Signing Block size")
	}
	blockStart := cdOffset - int(footerSize) - 8
	headerSize := binary.LittleEndian.Uint64(signedAPK[blockStart : blockStart+8])
	if headerSize != footerSize {
		return nil, errors.New("stamp channel: mismatched APK Signing Block sizes")
	}

	rawPairs := signedAPK[blockStart+8 : cdOffset-24]
	var kept []byte
	hasV2 := false
	for off := 0; off < len(rawPairs); {
		if len(rawPairs)-off < 12 {
			return nil, errors.New("stamp channel: truncated APK Signing Block entry")
		}
		pairLen := binary.LittleEndian.Uint64(rawPairs[off : off+8])
		off += 8
		if pairLen < 4 || pairLen > uint64(len(rawPairs)-off) {
			return nil, errors.New("stamp channel: malformed APK Signing Block entry")
		}
		id := binary.LittleEndian.Uint32(rawPairs[off : off+4])
		val := rawPairs[off+4 : off+int(pairLen)]
		off += int(pairLen)
		if id == signingBlockID {
			hasV2 = true
		}
		if id == ChannelBlockID {
			continue
		}
		kept = append(kept, signingBlockPair(id, val)...)
	}
	if !hasV2 {
		return nil, errors.New("stamp channel: APK Signing Block has no v2 signature")
	}
	kept = append(kept, signingBlockPair(ChannelBlockID, []byte(channel))...)
	newBlock := buildSigningBlock(kept)

	out := make([]byte, 0, blockStart+len(newBlock)+len(signedAPK)-cdOffset)
	out = append(out, signedAPK[:blockStart]...)
	out = append(out, newBlock...)
	out = append(out, signedAPK[cdOffset:]...)
	newCDOffset := blockStart + len(newBlock)
	newEOCD := newCDOffset + cdSize
	binary.LittleEndian.PutUint32(out[newEOCD+16:], uint32(newCDOffset))
	return out, nil
}

// ReadChannel reads NSGo's ChannelBlockID entry from an APK's Signing Block,
// returning "" when no channel entry is present.
func ReadChannel(r io.ReaderAt, size int64) (string, error) {
	const record = 22
	if size < record {
		return "", errors.New("read channel: file too small to be a ZIP archive")
	}
	tailLen := min(size, int64(record+0xffff))
	tail := make([]byte, tailLen)
	if _, err := r.ReadAt(tail, size-tailLen); err != nil {
		return "", err
	}
	eocd, err := findEndOfDirectory(tail)
	if err != nil {
		return "", err
	}
	cdOffset := int64(binary.LittleEndian.Uint32(tail[eocd+16:]))
	if cdOffset < 32 || cdOffset > size {
		return "", nil
	}
	var footer [24]byte
	if _, err := r.ReadAt(footer[:], cdOffset-24); err != nil {
		return "", err
	}
	if string(footer[8:]) != blockMagic {
		return "", nil
	}
	footerSize := binary.LittleEndian.Uint64(footer[:8])
	if footerSize < 24 || footerSize > maxSigningBlockBytes || int64(footerSize)+8 > cdOffset {
		return "", errors.New("read channel: invalid APK Signing Block size")
	}
	blockStart := cdOffset - int64(footerSize) - 8
	var header [8]byte
	if _, err := r.ReadAt(header[:], blockStart); err != nil {
		return "", err
	}
	if binary.LittleEndian.Uint64(header[:]) != footerSize {
		return "", errors.New("read channel: mismatched APK Signing Block sizes")
	}
	pairs := make([]byte, footerSize-24)
	if _, err := r.ReadAt(pairs, blockStart+8); err != nil {
		return "", err
	}
	for off := 0; off < len(pairs); {
		if len(pairs)-off < 12 {
			return "", errors.New("read channel: truncated APK Signing Block entry")
		}
		pairLen := binary.LittleEndian.Uint64(pairs[off : off+8])
		off += 8
		if pairLen < 4 || pairLen > uint64(len(pairs)-off) {
			return "", errors.New("read channel: malformed APK Signing Block entry")
		}
		id := binary.LittleEndian.Uint32(pairs[off : off+4])
		val := pairs[off+4 : off+int(pairLen)]
		off += int(pairLen)
		if id == ChannelBlockID {
			return strings.TrimSpace(string(val)), nil
		}
	}
	return "", nil
}

// contentDigest hashes each 1 MiB chunk of the sources, then the count and
// the chunk digests together, as v2 signatures specify. A chunk never
// spans two sources; the segments are the archive before the signing
// block, the central directory and the end of directory record.
func contentDigest(sources ...[]byte) []byte {
	chunks := 0
	for _, source := range sources {
		chunks += (len(source) + chunkSize - 1) / chunkSize
	}
	combined := append([]byte{0x5a}, uint32Bytes(uint32(chunks))...)
	for _, source := range sources {
		for len(source) > 0 {
			n := min(len(source), chunkSize)
			chunk := sha256.New()
			chunk.Write([]byte{0xa5})
			chunk.Write(uint32Bytes(uint32(n)))
			chunk.Write(source[:n])
			combined = append(combined, chunk.Sum(nil)...)
			source = source[n:]
		}
	}
	digest := sha256.Sum256(combined)
	return digest[:]
}

// lenBytes prefixes b with its length, the coding v2 uses throughout.
func lenBytes(b []byte) []byte {
	return join(uint32Bytes(uint32(len(b))), b)
}

func join(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func uint32Bytes(v uint32) []byte {
	return binary.LittleEndian.AppendUint32(nil, v)
}

func uint64Bytes(v uint64) []byte {
	return binary.LittleEndian.AppendUint64(nil, v)
}

// findEndOfDirectory returns the offset of the ZIP end of directory record.
func findEndOfDirectory(zip []byte) (int, error) {
	const record = 22
	for i := len(zip) - record; i >= 0 && i >= len(zip)-record-0xffff; i-- {
		if binary.LittleEndian.Uint32(zip[i:]) != endOfDirectory {
			continue
		}
		if int(binary.LittleEndian.Uint16(zip[i+20:])) == len(zip)-i-record {
			return i, nil
		}
	}
	return 0, errors.New("sign: no ZIP end of directory record")
}
