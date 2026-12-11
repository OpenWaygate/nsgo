package windows

import (
	"errors"
	"fmt"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/engine"
)

const (
	instancePipeMoreData = 234 // ERROR_MORE_DATA
	instanceReadChunk    = 64 << 10
)

var (
	errInstancePayloadTooLarge = errors.New("launch payload exceeds limit")
	errInstancePipeUnavailable = errors.New("single-instance pipe unavailable")
	errInstancePeerUntrusted   = errors.New("single-instance pipe server failed identity check")
)

type instancePeerIdentity struct {
	session uint32
	userSID string
}

// isValidUserSID reports whether sid is a canonical Windows SID string (S-1-...)
// containing only SID characters so it is safe to embed in SDDL.
func isValidUserSID(sid string) bool {
	if !strings.HasPrefix(sid, "S-1-") || len(sid) < 6 {
		return false
	}
	for i := 4; i < len(sid); i++ {
		c := sid[i]
		if (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return sid[len(sid)-1] != '-'
}

// instancePipeSDDL returns an SDDL descriptor with a protected DACL granting
// access exclusively to userSID.
func instancePipeSDDL(userSID string) (string, error) {
	if !isValidUserSID(userSID) {
		return "", fmt.Errorf("invalid Windows user SID %q", userSID)
	}
	return fmt.Sprintf("D:P(A;;GA;;;%s)", userSID), nil
}

// verifyInstancePeerIdentity ensures the pipe server runs in the same logon
// session and as the same user SID as the sender.
func verifyInstancePeerIdentity(self, server instancePeerIdentity) error {
	if !isValidUserSID(self.userSID) || !isValidUserSID(server.userSID) {
		return fmt.Errorf("%w: missing or invalid user SID", errInstancePeerUntrusted)
	}
	if server.session != self.session {
		return fmt.Errorf("%w: server session %d does not match sender session %d", errInstancePeerUntrusted, server.session, self.session)
	}
	if server.userSID != self.userSID {
		return fmt.Errorf("%w: server user %s does not match sender user %s", errInstancePeerUntrusted, server.userSID, self.userSID)
	}
	return nil
}

// verifyOwnerOnlyDACL verifies that an SDDL DACL string grants access solely to
// wantSID via explicit Allow ACEs and contains no entries for any other user or
// group.
func verifyOwnerOnlyDACL(sddl, wantSID string) error {
	if !isValidUserSID(wantSID) {
		return fmt.Errorf("invalid expected SID %q", wantSID)
	}
	_, after, ok := strings.Cut(sddl, "D:")
	if !ok {
		return fmt.Errorf("security descriptor %q has no DACL", sddl)
	}
	rest, _, _ := strings.Cut(after, "S:")
	firstACE := strings.IndexByte(rest, '(')
	if firstACE < 0 {
		return fmt.Errorf("DACL %q contains no ACEs", sddl)
	}
	aces := rest[firstACE:]
	count := 0
	for len(aces) > 0 {
		if aces[0] != '(' {
			return fmt.Errorf("unexpected trailing DACL text %q in %q", aces, sddl)
		}
		end := strings.IndexByte(aces, ')')
		if end < 0 {
			return fmt.Errorf("unterminated ACE in %q", sddl)
		}
		fields := strings.Split(aces[1:end], ";")
		if len(fields) != 6 {
			return fmt.Errorf("malformed ACE %q in %q", aces[:end+1], sddl)
		}
		aceType, rights, trustee := fields[0], fields[2], fields[5]
		if aceType != "A" {
			return fmt.Errorf("unexpected non-Allow ACE %q in %q", aces[:end+1], sddl)
		}
		if rights == "" {
			return fmt.Errorf("ACE %q has empty access rights in %q", aces[:end+1], sddl)
		}
		if !sddlTrusteeMatchesSID(trustee, wantSID) {
			return fmt.Errorf("ACE %q grants access to %q, want only %q", aces[:end+1], trustee, wantSID)
		}
		count++
		aces = aces[end+1:]
	}
	if count == 0 {
		return fmt.Errorf("DACL %q contains no ACEs", sddl)
	}
	return nil
}

// sddlTrusteeMatchesSID reports whether an SDDL ACE trustee string refers
// exclusively to wantSID, including the single-account well-known aliases that
// ConvertSecurityDescriptorToStringSecurityDescriptorW substitutes for
// built-in accounts (such as "LA" for the built-in Administrator RID 500).
func sddlTrusteeMatchesSID(trustee, wantSID string) bool {
	if trustee == wantSID {
		return true
	}
	switch trustee {
	case "LA":
		return strings.HasPrefix(wantSID, "S-1-5-21-") && strings.HasSuffix(wantSID, "-500")
	case "LG":
		return strings.HasPrefix(wantSID, "S-1-5-21-") && strings.HasSuffix(wantSID, "-501")
	case "SY":
		return wantSID == "S-1-5-18"
	case "LS":
		return wantSID == "S-1-5-19"
	case "NS":
		return wantSID == "S-1-5-20"
	default:
		return false
	}
}

// deliverInstanceLaunch verifies the pipe server's identity before allowing
// foreground focus or writing the launch payload.
func deliverInstanceLaunch(payload []byte, verify func() (uint32, error), allowForeground func(uint32), write func([]byte) error) error {
	ownerPID, err := verify()
	if err != nil {
		return err
	}
	if ownerPID != 0 && allowForeground != nil {
		allowForeground(ownerPID)
	}
	return write(payload)
}

// marshalInstanceLaunch encodes a second-launch payload and rejects payloads
// exceeding the shared single-instance limit before touching the pipe.
func marshalInstanceLaunch(l engine.Launch, task string) ([]byte, error) {
	payload := engine.MarshalLaunchJSON(l, task)
	if len(payload) > engine.MaxLaunchPayload {
		return nil, fmt.Errorf("%w (%d bytes, max %d)", errInstancePayloadTooLarge, len(payload), engine.MaxLaunchPayload)
	}
	return payload, nil
}

// readInstanceMessage assembles a single message-mode pipe payload across as
// many chunks as needed while readChunk reports moreData (ERROR_MORE_DATA),
// rejecting messages whose total size exceeds limit.
func readInstanceMessage(limit, chunkSize int, readChunk func(dst []byte) (n int, moreData bool, err error)) ([]byte, error) {
	if chunkSize <= 0 {
		chunkSize = instanceReadChunk
	}
	buf := make([]byte, chunkSize)
	var out []byte
	for {
		n, more, err := readChunk(buf)
		if err != nil {
			return nil, err
		}
		if n < 0 || n > len(buf) {
			return nil, fmt.Errorf("invalid instance pipe read length %d", n)
		}
		if n > 0 {
			if len(out)+n > limit {
				return nil, fmt.Errorf("%w (%d bytes max)", errInstancePayloadTooLarge, limit)
			}
			out = append(out, buf[:n]...)
		}
		if !more {
			return out, nil
		}
		if len(out) >= limit {
			return nil, fmt.Errorf("%w (%d bytes max)", errInstancePayloadTooLarge, limit)
		}
		if n == 0 {
			return nil, errors.New("empty instance pipe read with ERROR_MORE_DATA")
		}
	}
}
