package tunnel

import (
	"context"
	"encoding/binary"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// TestControlChannelPingMeasuresRealRTT is BackPack's "real ping": one
// timestamp goes out on the control channel, the peer echoes it, and the
// difference becomes the number on the dashboard card. No HTTP probe, no
// fabricated latency, and no dependency on the data plane being busy.
func TestControlChannelPingMeasuresRealRTT(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tun := &model.TunnelPair{Name: "ping-test"}
	reg := newStreamReg()
	ha, hb := &handle{}, &handle{}
	go pumpFrames(ctx, a, tun, reg, ha)
	go pumpFrames(ctx, b, tun, reg, hb)

	var ts [8]byte
	// 5ms in the past: the round trip must be measured from the timestamp
	// the link carried, not from whenever the echo happened to be read.
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().Add(-5*time.Millisecond).UnixNano()))
	if err := writeFrame(a, framePing, 0, ts[:]); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt64(&ha.rttMs) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if ms := atomic.LoadInt64(&ha.rttMs); ms < 1 || ms > 1000 {
		t.Fatalf("measured RTT = %d ms, want a small real round trip", ms)
	}
	if atomic.LoadInt64(&ha.lastByte) == 0 {
		t.Fatal("receiving a ping did not stamp the liveness gauge")
	}
}
