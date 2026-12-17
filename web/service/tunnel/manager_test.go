package tunnel

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// pipeAddr is a minimal net.Addr used by the in-memory test connections.
type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

func TestStreamIDsAreUniqueWithConcurrentConnections(t *testing.T) {
	reg := newStreamReg()
	firstID := reg.nextStreamID()
	secondID := reg.nextStreamID()
	if firstID == secondID {
		t.Fatalf("two concurrent connections share stream id %d", firstID)
	}
	reg.drop(firstID)
	reused := reg.nextStreamID()
	if reused == secondID {
		t.Fatal("a just-closed stream id was immediately reused while the peer may still hold it")
	}
}

func TestResolveBackendUsesOwnMap(t *testing.T) {
	tun := &model.TunnelPair{ForwardedPorts: model.ForwardedPortsSet([]model.TunnelPortMap{
		{Local: 443, Backend: "127.0.0.1:2096"},
	})}
	if got := resolveBackend(tun, 443); got != "127.0.0.1:2096" {
		t.Fatalf("resolveBackend = %q, want 127.0.0.1:2096", got)
	}
	if got := resolveBackend(tun, 22); got != "" {
		t.Fatalf("unmapped backend = %q, want empty", got)
	}
}

func TestFrameSizeIsBounded(t *testing.T) {
	header := make([]byte, frameHeaderLen)
	header[0] = frameTCPData
	header[5] = 0xff
	header[6] = 0xff
	header[7] = 0xff
	header[8] = 0xff
	c := &scriptedConn{reads: [][]byte{header}}
	_, _, _, err := readFrame(c)
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("readFrame error = %v, want ErrFrameTooLarge", err)
	}
}

// The production frame writers implement the frameWriter contract, so a whole
// frame is delivered as one write on every transport.
func TestFrameWritersAreAtomic(t *testing.T) {
	if _, ok := any(&lockedConn{}).(frameWriter); !ok {
		t.Fatal("*lockedConn must satisfy frameWriter")
	}
	if _, ok := any(&wsConn{}).(frameWriter); !ok {
		t.Fatal("*wsConn must satisfy frameWriter")
	}
}

type scriptedConn struct {
	mu    sync.Mutex
	reads [][]byte
	pos   int
}

func (c *scriptedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pos >= len(c.reads) {
		return 0, io.EOF
	}
	b := c.reads[c.pos]
	c.pos++
	n := copy(p, b)
	if n < len(b) {
		c.reads[c.pos-1] = b[n:]
		c.pos--
	}
	return n, nil
}
func (c *scriptedConn) Write(p []byte) (int, error)        { return len(p), nil }
func (c *scriptedConn) Close() error                       { return nil }
func (c *scriptedConn) LocalAddr() net.Addr                { return pipeAddr{} }
func (c *scriptedConn) RemoteAddr() net.Addr               { return pipeAddr{} }
func (c *scriptedConn) SetDeadline(t time.Time) error      { return nil }
func (c *scriptedConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *scriptedConn) SetWriteDeadline(t time.Time) error { return nil }
