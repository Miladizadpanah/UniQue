package tunnel

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/flynn/noise"
	"golang.org/x/crypto/hkdf"
)

// The stealth transport: plain TCP under a Noise NNpsk0 handshake, mirroring
// BackPack's stealth transport (internal/utils/network/noise.go) byte for
// byte at the crypto layer.
//
// Every other carrier announces itself: TLS opens with a ClientHello whose
// fingerprint a censor can recognise and block; a raw or KCP stream has its
// own tells. This one has none — the handshake is two short bursts of bytes
// indistinguishable from random, and the stream that follows is a
// ChaCha20-Poly1305 record layer that looks the same. There is nothing for
// deep packet inspection to match against.
//
// The pre-shared key is derived from the tunnel token both ends already
// hold, so the transport needs no key of its own. Because the key is mixed
// in from the very first message, a peer without the token cannot produce a
// message the responder accepts — it is dropped and nothing is sent back, so
// a probe or a port scan finds a dead port rather than a service to
// fingerprint.
//
// NNpsk0 gives an encrypted, mutually authenticated, forward-secret channel
// without static keys to distribute. It authenticates the peer as "holds
// the token", which is exactly the tunnel's own trust model; the token
// check in performControl still runs on top, unchanged.
//
// Records also hide their shape: each carries a random amount of zero
// filler INSIDE the encryption (a length byte plus the filler are AEAD
// plaintext), so a record's length on the wire says little about its
// payload. Padding is negotiated by a version byte in the handshake
// payload, which never travels in the clear.

const (
	// stealthPrologue binds the handshake transcript to this application. It
	// never travels on the wire — both ends mix it in and must agree — so a
	// handshake captured from somewhere else cannot be replayed into this
	// one.
	stealthPrologue = "backpack-noise-v1"

	// stealthMaxPayload is the most plaintext a single Noise message can
	// carry: the 65535-byte message ceiling less the 16-byte tag.
	stealthMaxPayload = 65535 - 16

	// stealthHandshakeTimeout bounds the handshake so a silent or stalling
	// peer cannot hold a half-open connection forever.
	stealthHandshakeTimeout = 15 * time.Second

	// stealthVersion is what this build advertises in its handshake payload.
	stealthVersion byte = 1

	// stealthMaxPad is the most filler a record can carry (one byte's
	// worth): enough that a record's length says little about its payload,
	// small enough that the average cost is noise.
	stealthMaxPad = 255

	// stealthPaddedMaxPayload is the most plaintext a padded record can
	// carry once the length byte and the largest filler are accounted for.
	stealthPaddedMaxPayload = stealthMaxPayload - 1 - stealthMaxPad

	stealthLenPrefix = 2
	stealthMaxFrame  = 65535
)

// stealthSuite is fixed rather than negotiated: X25519, ChaCha20-Poly1305,
// BLAKE2s. One good choice both ends assume needs no negotiation on the
// wire, and a negotiation is one more thing that could be fingerprinted.
var stealthSuite = noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashBLAKE2s)

// stealthPSK turns the tunnel token into the 32-byte pre-shared key.
func stealthPSK(token string) ([]byte, error) {
	psk := make([]byte, 32)
	r := hkdf.New(sha256.New, []byte(token), []byte("backpack-stealth-psk-v1"), nil)
	if _, err := io.ReadFull(r, psk); err != nil {
		return nil, err
	}
	return psk, nil
}

// stealthClientConn performs the initiator side of the handshake over raw
// and, on success, returns a net.Conn that transparently encrypts everything
// written to it and decrypts everything read from it.
func stealthClientConn(raw net.Conn, token string) (net.Conn, error) {
	return stealthHandshake(raw, token, true)
}

// stealthServerConn is the responder side of stealthClientConn.
func stealthServerConn(raw net.Conn, token string) (net.Conn, error) {
	return stealthHandshake(raw, token, false)
}

func stealthHandshake(raw net.Conn, token string, initiator bool) (net.Conn, error) {
	psk, err := stealthPSK(token)
	if err != nil {
		return nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:           stealthSuite,
		Pattern:               noise.HandshakeNN,
		Initiator:             initiator,
		Prologue:              []byte(stealthPrologue),
		PresharedKey:          psk,
		PresharedKeyPlacement: 0,
	})
	if err != nil {
		return nil, err
	}

	// A deadline for the whole handshake; cleared once it completes so the
	// connection's normal deadlines apply from then on.
	_ = raw.SetDeadline(time.Now().Add(stealthHandshakeTimeout))

	var sendCS, recvCS *noise.CipherState
	var peerVersion byte

	if initiator {
		// -> e
		msg, _, _, err := hs.WriteMessage(nil, []byte{stealthVersion})
		if err != nil {
			return nil, fmt.Errorf("stealth: build first message: %w", err)
		}
		if err := writeStealthFrame(raw, msg); err != nil {
			return nil, err
		}
		// <- e, ee
		in, err := readStealthFrame(raw)
		if err != nil {
			return nil, err
		}
		// A wrong token (or anything that is not the peer) fails here.
		payload, cs0, cs1, err := hs.ReadMessage(nil, in)
		if err != nil {
			return nil, fmt.Errorf("stealth: handshake rejected: %w", err)
		}
		peerVersion = stealthVersionFromPayload(payload)
		sendCS, recvCS = cs0, cs1 // initiator sends with cs0, receives with cs1
	} else {
		// -> e
		in, err := readStealthFrame(raw)
		if err != nil {
			return nil, err
		}
		payload, _, _, err := hs.ReadMessage(nil, in)
		if err != nil {
			return nil, fmt.Errorf("stealth: handshake rejected: %w", err)
		}
		peerVersion = stealthVersionFromPayload(payload)

		// Answer in kind: a peer that sent no version cannot read one, and
		// against an initiator that predates this the reply must look
		// exactly as it always did.
		var reply []byte
		if peerVersion > 0 {
			reply = []byte{stealthVersion}
		}
		// <- e, ee
		msg, cs0, cs1, err := hs.WriteMessage(nil, reply)
		if err != nil {
			return nil, fmt.Errorf("stealth: build reply: %w", err)
		}
		if err := writeStealthFrame(raw, msg); err != nil {
			return nil, err
		}
		sendCS, recvCS = cs1, cs0 // responder sends with cs1, receives with cs0
	}

	_ = raw.SetDeadline(time.Time{})

	if sendCS == nil || recvCS == nil {
		return nil, errors.New("stealth: handshake did not complete")
	}

	// Padding needs both ends: one side padding and the other not reading
	// the length byte would corrupt every record.
	pad := peerVersion >= stealthVersion

	return &stealthConn{Conn: raw, send: sendCS, recv: recvCS, pad: pad}, nil
}

// stealthVersionFromPayload reads the version a peer advertised. An empty
// payload is a peer that predates the negotiation: version 0.
func stealthVersionFromPayload(payload []byte) byte {
	if len(payload) == 0 {
		return 0
	}
	return payload[0]
}

// stealthFrameReader reads length-prefixed records and keeps its place
// across errors: a read deadline can expire with half a header or half a
// record already taken off the socket, and dropping those bytes would lose
// the stream. The next call carries on where this one stopped.
type stealthFrameReader struct {
	header  [stealthLenPrefix]byte
	headerN int
	buf     []byte
	bufN    int
}

func (f *stealthFrameReader) read(r io.Reader) ([]byte, error) {
	if f.headerN < stealthLenPrefix {
		n, err := io.ReadFull(r, f.header[f.headerN:])
		f.headerN += n
		if err != nil {
			return nil, stealthMidRecord(err, f.headerN)
		}
	}
	size := int(binary.BigEndian.Uint16(f.header[:]))
	if size == 0 {
		return nil, errors.New("stealth: empty frame")
	}
	if cap(f.buf) < size {
		f.buf = make([]byte, size)
	}
	f.buf = f.buf[:size]
	n, err := io.ReadFull(r, f.buf[f.bufN:])
	f.bufN += n
	if err != nil {
		return nil, stealthMidRecord(err, f.bufN)
	}
	f.headerN, f.bufN = 0, 0
	return f.buf, nil
}

func stealthMidRecord(err error, taken int) error {
	if taken > 0 && errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// stealthConn is an encrypted net.Conn: the record layer over a completed
// Noise handshake. Plaintext written to it is split into Noise messages,
// each length-prefixed and encrypted; ciphertext read from it is decrypted
// and buffered.
type stealthConn struct {
	net.Conn

	// pad reports whether both ends agreed to pad their records. Set once
	// at handshake time and never written again.
	pad bool

	writeMu  sync.Mutex
	send     *noise.CipherState
	padBuf   []byte // reused plaintext buffer: length byte, payload, filler
	frameBuf []byte // the record as it goes on the wire

	readMu  sync.Mutex
	recv    *noise.CipherState
	readBuf []byte // decrypted plaintext not yet handed to the caller
	in      stealthFrameReader
}

// NetConn is the connection under the record layer, as tls.Conn names it:
// for socket options, never for reading or writing.
func (c *stealthConn) NetConn() net.Conn { return c.Conn }

// Write encrypts p and sends it as one or more Noise records. It honours
// net.Conn semantics: on success every byte of p has been written.
func (c *stealthConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	limit := stealthMaxPayload
	if c.pad {
		limit = stealthPaddedMaxPayload
	}

	total := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > limit {
			chunk = chunk[:limit]
		}
		// Two bytes reserved for the length, then the ciphertext appended
		// after them, so the record is built once and written once.
		c.frameBuf = append(c.frameBuf[:0], 0, 0)
		frame, err := c.send.Encrypt(c.frameBuf, nil, c.plaintext(chunk))
		if err != nil {
			return total, err
		}
		c.frameBuf = frame
		if len(frame)-stealthLenPrefix > stealthMaxFrame {
			return total, fmt.Errorf("stealth: message too large (%d bytes)", len(frame)-stealthLenPrefix)
		}
		binary.BigEndian.PutUint16(frame[:stealthLenPrefix], uint16(len(frame)-stealthLenPrefix))
		if _, err := c.Conn.Write(frame); err != nil {
			return total, err
		}
		total += len(chunk)
		p = p[len(chunk):]
	}
	return total, nil
}

// plaintext returns what actually goes into a record: the chunk itself when
// this connection does not pad, and otherwise the chunk wrapped in a length
// byte and a random amount of zero filler. The filler is encrypted before
// it is sent, so its content is indistinguishable from anything else; only
// the length has to be unpredictable, and that is what is drawn.
//
// The caller holds writeMu, which is also what makes reusing the buffer
// safe.
func (c *stealthConn) plaintext(chunk []byte) []byte {
	if !c.pad {
		return chunk
	}

	padLen := rand.IntN(stealthMaxPad + 1)
	need := 1 + len(chunk) + padLen
	if cap(c.padBuf) < need {
		c.padBuf = make([]byte, need)
	}
	c.padBuf = c.padBuf[:need]

	c.padBuf[0] = byte(padLen)
	copy(c.padBuf[1:], chunk)
	// The filler must be zeroed rather than left as whatever the buffer
	// held: it is reused across records, so skipping this would send the
	// tail of a previous record's plaintext as this one's padding.
	clear(c.padBuf[1+len(chunk):])

	return c.padBuf
}

// unpad strips what plaintext added. It is strict about the lengths because
// a record that does not describe itself is either a bug or a peer that
// should not be trusted to keep going.
func (c *stealthConn) unpad(plain []byte) ([]byte, error) {
	if !c.pad {
		return plain, nil
	}
	if len(plain) < 1 {
		return nil, errors.New("stealth: padded record is empty")
	}
	padLen := int(plain[0])
	if 1+padLen > len(plain) {
		return nil, fmt.Errorf("stealth: padded record claims %d bytes of padding in %d bytes", padLen, len(plain))
	}
	return plain[1 : len(plain)-padLen], nil
}

// Read returns decrypted plaintext, reading and decrypting another record
// only when its buffer is empty.
func (c *stealthConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	// A loop rather than a single attempt: a padded record can legitimately
	// carry no payload at all, and returning (0, nil) from Read is an answer
	// callers are entitled not to expect.
	for len(c.readBuf) == 0 {
		frame, err := c.in.read(c.Conn)
		if err != nil {
			return 0, err
		}
		plain, err := c.recv.Decrypt(frame[:0], nil, frame)
		if err != nil {
			// A record that does not authenticate is not a short read to
			// paper over — the stream's integrity is gone. Surface it.
			return 0, fmt.Errorf("stealth: record failed authentication: %w", err)
		}
		if plain, err = c.unpad(plain); err != nil {
			return 0, err
		}
		c.readBuf = plain
	}

	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	return n, nil
}

// writeStealthFrame prefixes a message with its length and writes it whole.
// This is the handshake's path, which sends a few short messages in the life
// of a connection; the record layer builds its frame in a reused buffer.
func writeStealthFrame(w io.Writer, msg []byte) error {
	if len(msg) > stealthMaxFrame {
		return fmt.Errorf("stealth: handshake message too large (%d bytes)", len(msg))
	}
	buf := make([]byte, stealthLenPrefix+len(msg))
	binary.BigEndian.PutUint16(buf[:stealthLenPrefix], uint16(len(msg)))
	copy(buf[stealthLenPrefix:], msg)
	_, err := w.Write(buf)
	return err
}

func readStealthFrame(r io.Reader) ([]byte, error) {
	var hdr [stealthLenPrefix]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	size := int(binary.BigEndian.Uint16(hdr[:]))
	if size == 0 {
		return nil, errors.New("stealth: empty handshake frame")
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
