//go:build android

package attest

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// On Android, package attest talks to the Java runtime's Play Integrity
// Standard API reflection hook over internal/driver's attestation channel
// (matching package gameservices and package cloud). When Play Integrity is not
// linked or android.play_integrity_project is not configured, IntegrityToken
// answers ErrUnavailable cleanly.

type androidCommand struct {
	Op          string `json:"op"`
	ID          uint64 `json:"id,omitzero"`
	RequestHash string `json:"requestHash,omitempty"`
}

type androidReport struct {
	Type   string `json:"type"` // token
	ID     uint64 `json:"id"`
	Token  string `json:"token,omitempty"`
	Error  string `json:"error,omitempty"`
	Detail string `json:"detail,omitempty"`
}

var androidBridge struct {
	once    sync.Once
	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]func(string, error)
}

func listenAndroid() {
	androidBridge.once.Do(func() {
		androidBridge.mu.Lock()
		androidBridge.pending = map[uint64]func(string, error){}
		androidBridge.mu.Unlock()
		driver.HearAttest(hearAndroid)
	})
}

func hearAndroid(data []byte) {
	var r androidReport
	if json.Unmarshal(data, &r) != nil {
		return
	}
	androidBridge.mu.Lock()
	done, ok := androidBridge.pending[r.ID]
	delete(androidBridge.pending, r.ID)
	androidBridge.mu.Unlock()
	if !ok || done == nil {
		return
	}
	err := androidError(r.Error, r.Detail)
	if err != nil {
		done("", err)
		return
	}
	done(r.Token, nil)
}

func androidError(code, detail string) error {
	var base error
	switch code {
	case "":
		return nil
	case "unsupported":
		base = ErrUnsupported
	case "unavailable":
		base = ErrUnavailable
	case "invalid_input":
		base = ErrInvalidInput
	default:
		if detail != "" {
			return errors.New("attest: " + detail)
		}
		return ErrUnavailable
	}
	if detail != "" {
		return fmt.Errorf("%w: %s", base, detail)
	}
	return base
}

func platformAppleSupported() bool {
	return false
}

func platformSupported() bool {
	return driver.AttestAvailable()
}

func platformGenerateKey(done func(string, error)) {
	done("", ErrUnsupported)
}

func platformAttestKey(_ string, _ []byte, done func([]byte, error)) {
	done(nil, ErrUnsupported)
}

func platformAssert(_ string, _ []byte, done func([]byte, error)) {
	done(nil, ErrUnsupported)
}

func platformDeviceToken(done func([]byte, error)) {
	done(nil, ErrUnsupported)
}

func platformIntegrityToken(requestHash string, done func(string, error)) {
	listenAndroid()
	if !driver.AttestConnected() {
		done("", ErrUnavailable)
		return
	}
	androidBridge.mu.Lock()
	androidBridge.nextID++
	id := androidBridge.nextID
	androidBridge.pending[id] = done
	androidBridge.mu.Unlock()

	msg, err := json.Marshal(androidCommand{
		Op:          "integrityToken",
		ID:          id,
		RequestHash: requestHash,
	})
	if err != nil {
		androidBridge.mu.Lock()
		delete(androidBridge.pending, id)
		androidBridge.mu.Unlock()
		done("", ErrUnavailable)
		return
	}
	driver.SendAttest(msg)
}
