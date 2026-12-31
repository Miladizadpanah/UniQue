package tunnel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// A single forwarded connection that stopped reading used to block
// pumpFrames' Write on the local socket. Because that one goroutine is also
// the reader of EVERY frame on the control channel, keepalives and the RTT
// pong stopped too: the panel showed "up" with a frozen ping, the watchdog
// wrote "no byte movement in 45s", and the phone's VLESS handshake timed out.
// BackPack never has this failure mode: it opens one smux stream per user
// connection and gives each a pair of relay goroutines.
func TestPumpKeepsAnsweringPingsWhenOneStreamIsWedged(t *testing.T) {
	ctrl, peerEnd := net.Pipe()
	defer ctrl.Close()
	defer peerEnd.Close()
	wedgedLocal, wedgedPeer := net.Pipe()
	defer wedgedLocal.Close()
	defer wedgedPeer.Close() // nobody ever reads this: its writes block

	reg := newStreamReg()
	reg.putLocal(1, wedgedLocal)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &handle{}
	go pumpFrames(ctx, peerEnd, &model.TunnelPair{Name: "hol-test"}, reg, h)

	if err := writeFrame(ctrl, frameTCPData, 1, []byte("a client that never reads")); err != nil {
		t.Fatal(err)
	}
	// This ping must still be read and echoed while stream 1 is wedged.
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().UnixNano()))
	if err := writeFrame(ctrl, framePing, 0, ts[:]); err != nil {
		t.Fatal(err)
	}
	ctrl.SetReadDeadline(time.Now().Add(2 * time.Second))
	typ, _, payload, err := readFrame(ctrl)
	if err != nil {
		t.Fatalf("the pump was blocked by the wedged stream: no pong (%v)", err)
	}
	if typ != framePong || string(payload) != string(ts[:]) {
		t.Fatalf("frame = %d %x, want the echoed ping timestamp", typ, payload)
	}
}

// frameWriterConn is a carrier whose data-frame write wedges until released.
// It lets us prove control frames are not queued behind a bulk data frame.
type frameWriterConn struct {
	net.Conn
	dataStarted chan struct{}
	release     chan struct{}
	control     chan byte
	deadline    time.Time
}

func (c *frameWriterConn) SetWriteDeadline(t time.Time) error {
	c.deadline = t
	return nil
}

func (c *frameWriterConn) WriteFrame(hdr, payload []byte) error {
	if len(hdr) > 0 && hdr[0] == frameTCPData {
		close(c.dataStarted)
		var timer <-chan time.Time
		if !c.deadline.IsZero() {
			t := time.NewTimer(time.Until(c.deadline))
			defer t.Stop()
			timer = t.C
		}
		select {
		case <-c.release:
			return nil
		case <-timer:
			return os.ErrDeadlineExceeded
		}
	}
	c.control <- hdr[0]
	return nil
}

// A carrier whose DATA frame write wedges forever must not hold the frame
// mutex forever: the data lane's write deadline ends it, and the carrier is
// declared dead so the engine reconnects instead of showing "up" forever.
func TestWedgedDataWriteCannotFreezeTheCarrier(t *testing.T) {
	old := frameWriteTimeout
	frameWriteTimeout = 150 * time.Millisecond
	defer func() { frameWriteTimeout = old }()
	raw, peer := net.Pipe()
	defer peer.Close()
	carrier := &frameWriterConn{
		Conn:        raw,
		dataStarted: make(chan struct{}),
		release:     make(chan struct{}),
		control:     make(chan byte, 8),
	}
	lc := newLockedConn(carrier)
	defer lc.Close()

	if err := writeFrame(lc, frameTCPData, 7, []byte("bulk")); err != nil {
		t.Fatalf("queueing a data frame must not block on the carrier: %v", err)
	}
	select {
	case <-carrier.dataStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the frame writer never started")
	}
	done := make(chan error, 1)
	go func() { done <- writeFrame(lc, frameKeepalive, 0, nil) }()
	select {
	case <-done:
		// A nil return means the keepalive was queued before the carrier
		// failed; an error means the failure was reported. Either is a
		// bounded answer — the old code blocked here forever.
	case <-time.After(3 * time.Second):
		t.Fatal("a wedged data write still held the carrier (no bounded failure)")
	}
	select {
	case <-carrier.release:
		t.Fatal("the data write finished although it was supposed to stay wedged")
	default:
	}
	// The carrier is dead for real: pumpFrames must see an EOF and the
	// engine must reconnect instead of sitting "up" with a stale RTT.
	peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf [1]byte
	if _, err := peer.Read(buf[:]); err == nil {
		t.Fatal("the failed carrier was left open (no reconnect, watchdog stall)")
	}
}

// slowFrameConn makes each DATA frame expensive. Control frames must not
// wait in that lane: the panel's 5s ping and 15s keepalive are exactly the
// frames that used to sit behind a busy forwarded port.
type slowFrameConn struct {
	net.Conn
	control chan byte
}

func (c *slowFrameConn) WriteFrame(hdr, payload []byte) error {
	if len(hdr) > 0 && hdr[0] == frameTCPData {
		time.Sleep(20 * time.Millisecond)
		return nil
	}
	c.control <- hdr[0]
	return nil
}

func TestControlLaneIsNotQueuedBehindBulkData(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	carrier := &slowFrameConn{Conn: raw, control: make(chan byte, 8)}
	lc := newLockedConn(carrier)
	defer lc.Close()
	for i := 0; i < 60; i++ {
		if err := writeFrame(lc, frameTCPData, uint32(i), []byte("bulk")); err != nil {
			t.Fatal(err)
		}
	}
	// 60 data frames take 1.2s on this carrier. A control frame in the same
	// lane would inherit that delay; in its own lane it arrives immediately.
	if err := writeFrame(lc, frameKeepalive, 0, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-carrier.control:
		if got != frameKeepalive {
			t.Fatalf("control frame = %d, want %d", got, frameKeepalive)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("the keepalive was queued behind bulk data frames")
	}
}

// A blank Backend resolves to 127.0.0.1:<forwarded port> on the CLIENT half.
// The preflight must flag that on the row instead of letting every forwarded
// connection fail silently, while leaving a reachable backend alone.
func TestPreflightFlagsBlankBackendWithoutALocalService(t *testing.T) {
	free := testFreePort(t)
	setMaps := func(m model.TunnelPortMap) string {
		b, err := json.Marshal([]model.TunnelPortMap{m})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	tun := &model.TunnelPair{
		Id:             987654,
		Name:           "preflight-test",
		Role:           model.TunnelRoleClient,
		ForwardedPorts: setMaps(model.TunnelPortMap{Local: free}),
	}
	streamErrorMu.Lock()
	delete(streamErrorLast, tun.Id)
	streamErrorMu.Unlock()

	preflightBackends(tun)
	streamErrorMu.Lock()
	_, flagged := streamErrorLast[tun.Id]
	streamErrorMu.Unlock()
	if !flagged {
		t.Fatal("a blank backend with no local service was not reported")
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", free))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tun.ForwardedPorts = setMaps(model.TunnelPortMap{Local: free, Backend: fmt.Sprintf("127.0.0.1:%d", free)})
	streamErrorMu.Lock()
	delete(streamErrorLast, tun.Id)
	streamErrorMu.Unlock()
	preflightBackends(tun)
	streamErrorMu.Lock()
	_, flagged = streamErrorLast[tun.Id]
	streamErrorMu.Unlock()
	if flagged {
		t.Fatal("a reachable backend was reported as broken")
	}
}
