package android

import (
	"errors"
	"fmt"
	"sync"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// Protocol handshake versions, statuses, surface ID ranges, and feature flags.
// Kept in sync with Protocol.java (checked by TestJavaHandshakeConstantsMatchGo).
const (
	protocolVersion    uint32 = 2
	protocolMinVersion uint32 = 1

	handshakeAccepted byte = 0
	handshakeRejected byte = 1

	// surfaceClientBase is the first surface ID allocated by Java (NsgoEngine)
	// for independent attached NsgoView surfaces, keeping them disjoint from
	// Go-allocated overlay surface IDs (1..).
	surfaceClientBase uint32 = 0x40000000

	featExtendedMessages  uint64 = 1 << 0
	featBulkTransfer      uint64 = 1 << 1
	featMultiSurface      uint64 = 1 << 2
	featGenerationFencing uint64 = 1 << 3
	featProcessChannel    uint64 = 1 << 4
	featNativeCheckpoint  uint64 = 1 << 5
	featTextBatch         uint64 = 1 << 6
	// featClipboard is a runtime that reads extClipboard: sensitive writes and the clears of expiring ones.
	featClipboard uint64 = 1 << 7
	// featAppShortcuts is a runtime that reads extAppShortcuts and updates Android's ShortcutManager dynamic shortcuts.
	featAppShortcuts uint64 = 1 << 8

	supportedProtocolFeatures uint64 = featExtendedMessages |
		featBulkTransfer |
		featMultiSurface |
		featGenerationFencing |
		featProcessChannel |
		featNativeCheckpoint |
		featTextBatch |
		featClipboard |
		featAppShortcuts
)

// errIncompatibleProtocol wraps protocol version negotiation failures so callers
// can distinguish a deterministic version mismatch from a transient I/O error.
var errIncompatibleProtocol = errors.New("nsgo: incompatible Android runtime protocol")

// handshakeRequest is the startup greeting Java (NsgoEngine) sends in msgEngineHandshake.
type handshakeRequest struct {
	ProtocolVersion     uint32
	MinSupportedVersion uint32
	EngineID            string
	Features            uint64
}

// handshakeReply is Go's response in extEngineHandshake.
type handshakeReply struct {
	Status              byte
	ProtocolVersion     uint32
	MinSupportedVersion uint32
	NegotiatedVersion   uint32
	EngineID            string
	NegotiatedFeatures  uint64
	Reason              string
}

func writeHandshakeRequest(w *writer, req handshakeRequest) {
	w.u32(req.ProtocolVersion)
	w.u32(req.MinSupportedVersion)
	w.str(req.EngineID)
	w.u64(req.Features)
}

func readHandshakeRequest(r *reader) (handshakeRequest, error) {
	// Minimum size: u32 version + u32 minVersion + u32 engineID len + u64 features = 20 bytes.
	if len(r.buf) < 20 {
		return handshakeRequest{}, fmt.Errorf("%w: truncated engine handshake request (%d bytes)", errIncompatibleProtocol, len(r.buf))
	}
	version := r.u32()
	minVersion := r.u32()
	idLen := int(r.u32())
	if idLen < 0 || len(r.buf) < idLen+8 {
		return handshakeRequest{}, fmt.Errorf("%w: invalid engine handshake engineID length %d", errIncompatibleProtocol, idLen)
	}
	engineID := string(r.buf[:idLen])
	r.buf = r.buf[idLen:]
	features := r.u64()
	return handshakeRequest{
		ProtocolVersion:     version,
		MinSupportedVersion: minVersion,
		EngineID:            engineID,
		Features:            features,
	}, nil
}

func writeHandshakeReply(w *writer, rep handshakeReply) {
	w.byte(rep.Status)
	w.u32(rep.ProtocolVersion)
	w.u32(rep.MinSupportedVersion)
	w.u32(rep.NegotiatedVersion)
	w.str(rep.EngineID)
	w.u64(rep.NegotiatedFeatures)
	w.str(rep.Reason)
}

func readHandshakeReply(r *reader) (handshakeReply, error) {
	// Minimum size: u8 status + 3*u32 versions + u32 idLen + u64 features + u32 reasonLen = 29 bytes.
	if len(r.buf) < 29 {
		return handshakeReply{}, fmt.Errorf("%w: truncated engine handshake reply (%d bytes)", errIncompatibleProtocol, len(r.buf))
	}
	status := r.byte()
	if status != handshakeAccepted && status != handshakeRejected {
		return handshakeReply{}, fmt.Errorf("%w: unknown handshake status %d", errIncompatibleProtocol, status)
	}
	version := r.u32()
	minVersion := r.u32()
	negotiated := r.u32()
	idLen := int(r.u32())
	if idLen < 0 || len(r.buf) < idLen+8+4 {
		return handshakeReply{}, fmt.Errorf("%w: invalid engine handshake reply engineID length %d", errIncompatibleProtocol, idLen)
	}
	engineID := string(r.buf[:idLen])
	r.buf = r.buf[idLen:]
	features := r.u64()
	reasonLen := int(r.u32())
	if reasonLen < 0 || len(r.buf) < reasonLen {
		return handshakeReply{}, fmt.Errorf("%w: invalid engine handshake reply reason length %d", errIncompatibleProtocol, reasonLen)
	}
	reason := string(r.buf[:reasonLen])
	r.buf = r.buf[reasonLen:]
	return handshakeReply{
		Status:              status,
		ProtocolVersion:     version,
		MinSupportedVersion: minVersion,
		NegotiatedVersion:   negotiated,
		EngineID:            engineID,
		NegotiatedFeatures:  features,
		Reason:              reason,
	}, nil
}

// negotiateHandshake validates peer version bounds against local bounds and
// computes the intersected protocol version and feature bitmap.
func negotiateHandshake(localVersion, localMinVersion uint32, localFeatures uint64, req handshakeRequest) (handshakeReply, error) {
	reply := handshakeReply{
		Status:              handshakeRejected,
		ProtocolVersion:     localVersion,
		MinSupportedVersion: localMinVersion,
		EngineID:            req.EngineID,
	}
	if localVersion == 0 || localMinVersion == 0 || localMinVersion > localVersion {
		reply.Reason = fmt.Sprintf("invalid local protocol range v%d..v%d", localMinVersion, localVersion)
		return reply, fmt.Errorf("%w: %s", errIncompatibleProtocol, reply.Reason)
	}
	if req.ProtocolVersion == 0 || req.MinSupportedVersion == 0 || req.MinSupportedVersion > req.ProtocolVersion {
		reply.Reason = fmt.Sprintf("invalid Java runtime protocol range v%d..v%d (Go supports v%d..v%d)",
			req.MinSupportedVersion, req.ProtocolVersion, localMinVersion, localVersion)
		return reply, fmt.Errorf("%w: %s", errIncompatibleProtocol, reply.Reason)
	}
	if req.ProtocolVersion < localMinVersion || localVersion < req.MinSupportedVersion {
		reply.Reason = fmt.Sprintf("Go supports protocol v%d..v%d, but Java runtime supports v%d..v%d; rebuild the Android runtime or update Go",
			localMinVersion, localVersion, req.MinSupportedVersion, req.ProtocolVersion)
		return reply, fmt.Errorf("%w: %s", errIncompatibleProtocol, reply.Reason)
	}
	negotiated := min(localVersion, req.ProtocolVersion)
	features := localFeatures & req.Features
	if negotiated < 2 {
		// Legacy v1 protocol does not negotiate v2 multi-surface, checkpoint, text batch, clipboard or app shortcuts extensions.
		features &^= featMultiSurface | featGenerationFencing | featProcessChannel | featNativeCheckpoint | featTextBatch | featClipboard | featAppShortcuts
	}
	reply.Status = handshakeAccepted
	reply.NegotiatedVersion = negotiated
	reply.NegotiatedFeatures = features
	return reply, nil
}

// evaluateLegacyPeer decides whether a pre-handshake (v1) Java runtime may
// continue in degraded v1 mode under localMinVersion.
func evaluateLegacyPeer(localVersion, localMinVersion uint32) (uint32, error) {
	if localMinVersion <= 1 {
		return 1, nil
	}
	return 0, fmt.Errorf("%w: legacy Java runtime (v1) is below minimum supported protocol v%d (Go supports v%d..v%d); rebuild the Android runtime",
		errIncompatibleProtocol, localMinVersion, localMinVersion, localVersion)
}

// surfaceFence tracks the live 64-bit attachment generation and detach boundary
// for each surface so late events from superseded generations are dropped.
type surfaceFence struct {
	mu    sync.RWMutex
	state map[uint32]*surfaceGenState
}

type surfaceGenState struct {
	active   uint64
	detached bool
	closed   bool
}

func newSurfaceFence() *surfaceFence {
	return &surfaceFence{state: map[uint32]*surfaceGenState{}}
}

// attach records a new active attachment generation for surface id.
// Returns false if the generation is stale (<= current active generation) or
// the surface was already permanently closed.
func (f *surfaceFence) attach(id uint32, generation uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.state[id]
	if st == nil {
		st = &surfaceGenState{}
		f.state[id] = st
	}
	if st.closed {
		return false
	}
	if generation > 0 && st.active > 0 && generation < st.active {
		return false
	}
	st.active = generation
	st.detached = false
	return true
}

// detach marks surface id detached at generation, advancing the fence so any
// event from generation or older is rejected until a newer attach arrives.
func (f *surfaceFence) detach(id uint32, generation uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.state[id]
	if st == nil {
		st = &surfaceGenState{}
		f.state[id] = st
	}
	st.active = max(st.active, generation)
	st.detached = true
}

// end permanently closes a non-primary surface id so no further events pass.
func (f *surfaceFence) end(id uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.state[id]
	if st == nil {
		st = &surfaceGenState{}
		f.state[id] = st
	}
	st.detached = true
	st.closed = true
}

// permits reports whether an event on surface id for nodeID carrying generation
// (0 for legacy untagged peers) belongs to the current live attachment.
func (f *surfaceFence) permits(id uint32, nodeID driver.NodeID, generation uint64) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	st := f.state[id]
	if st == nil {
		// Legacy surface 0 before any explicit attach/detach.
		return id == 0 && generation == 0
	}
	if st.closed {
		return false
	}
	if st.detached && nodeID != 0 {
		return false
	}
	if generation == 0 {
		// Untagged legacy peer event: allowed while attached (or node-less control event).
		return true
	}
	if st.detached {
		// Node-less control events while detached are allowed only if not from an older generation.
		return generation >= st.active
	}
	return st.active == 0 || generation == st.active
}

// activeGeneration returns the current generation recorded for surface id.
func (f *surfaceFence) activeGeneration(id uint32) uint64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if st := f.state[id]; st != nil {
		return st.active
	}
	return 0
}
