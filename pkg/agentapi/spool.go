package agentapi

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// A spooler listener handles exactly one authenticated document. The agent
// greets first so a stale port pointing at a raw printer never receives a probe.
// Bind both directions to the fresh greeting and the selected printer.
const MaxSpoolBytes = 32 << 20

type SpoolResult struct {
	JobID    uint32
	Bytes    int
	Error    string
	Rejected bool // positive acknowledgement that no document was submitted
	// Older servers treat every rejection as terminal. Only a rejected
	// job with no ID and zero bytes may opt into the server's retry policy.
	Retryable bool `json:"Retryable,omitempty"`
}

func DirectKey(token, printerID string) [32]byte {
	return transportKey(token, "cps/direct/v1/"+printerID)
}

func SpoolKey(token, printerID string) [32]byte {
	return transportKey(token, "cps/windows-spool/v1/"+printerID)
}

func transportKey(token, scope string) [32]byte {
	h := hmac.New(sha256.New, []byte(token))
	h.Write([]byte(scope))
	return [32]byte(h.Sum(nil))
}

type Stream struct {
	rw       io.ReadWriter
	cipher   cipher.AEAD
	greeting []byte
}

// NewStream authenticates the peer before accepting any job-sized records.
// Both endpoints supply fresh randomness so replaying a previous agent greeting
// and its recorded responses cannot forge a status or job acknowledgement.
func NewStream(rw io.ReadWriter, key [32]byte, agent bool) (*Stream, error) {
	return newStream(rw, key, agent, nil)
}

// AcceptSpoolStream calls admit after authenticating the server and before
// sending "ready". A refusal ends the handshake before any job can be sent.
// The caller owns any reservation even if sending "ready" subsequently fails.
func AcceptSpoolStream(rw io.ReadWriter, key [32]byte, admit func() bool) (*Stream, error) {
	return newStream(rw, key, true, admit)
}

func newStream(rw io.ReadWriter, key [32]byte, agent bool, admit func() bool) (*Stream, error) {
	s, err := greet(rw, key, agent)
	if err != nil {
		return nil, err
	}
	challenge := make([]byte, 16)
	if agent {
		challenge, err = s.ReadFrame("authenticate", len(challenge))
		if err != nil || len(challenge) != 16 {
			return nil, errors.New("invalid server proof")
		}
		if admit != nil && !admit() {
			return nil, errors.New("agent busy")
		}
	} else {
		rand.Read(challenge)
		if err := s.WriteFrame("authenticate", challenge); err != nil {
			return nil, err
		}
	}
	s.greeting = append(s.greeting, challenge...)
	if agent {
		err = s.WriteFrame("ready", nil)
	} else {
		_, err = s.ReadFrame("ready", 0)
	}
	return s, err
}

func greet(rw io.ReadWriter, key [32]byte, agent bool) (*Stream, error) {
	if key == ([32]byte{}) {
		return nil, errors.New("missing agent key")
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	s := &Stream{rw: rw, cipher: a}
	if agent {
		s.greeting = a.Seal(nil, nil, nil, []byte("hello"))
		var n int
		n, err = rw.Write(s.greeting)
		if n != len(s.greeting) && err == nil {
			err = io.ErrShortWrite
		}
	} else {
		s.greeting = make([]byte, a.Overhead())
		if _, err = io.ReadFull(rw, s.greeting); err == nil {
			_, err = a.Open(nil, nil, s.greeting, []byte("hello"))
		}
	}
	return s, err
}

var errFullFrame = errors.New("complete frame may have been sent")

func (s *Stream) WriteFrame(kind string, data []byte) error {
	frame := s.cipher.Seal(make([]byte, 4), nil, data, append([]byte(kind), s.greeting...))
	binary.BigEndian.PutUint32(frame, uint32(len(frame)-4))
	n, err := s.rw.Write(frame)
	if err != nil && n == len(frame) {
		return fmt.Errorf("%w: %w", errFullFrame, err)
	}
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

func (s *Stream) ReadFrame(kind string, limit int) ([]byte, error) {
	var header [4]byte
	// An idle timeout before a record can be resumed. A truncated record
	// invalidates the stream and must never be parsed as a new header.
	if n, err := io.ReadFull(s.rw, header[:]); err != nil {
		if n == 0 {
			return nil, err
		}
		return nil, errors.New("truncated agent header")
	}
	size := binary.BigEndian.Uint32(header[:])
	if size > uint32(limit+s.cipher.Overhead()) {
		return nil, errors.New("oversized agent frame")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(s.rw, data); err != nil {
		return nil, errors.New("truncated agent record")
	}
	return s.cipher.Open(data[:0], nil, data, append([]byte(kind), s.greeting...))
}
