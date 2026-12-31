package tunnel

// The preset's speed, applied to the data path.
//
// BackPack's performance presets are not a label on a row: they set socket
// buffers, relay batch sizes and the KCP/smux windows on BOTH ends. An
// inbound routed through a tunnel inherits its tunnel's preset, so the
// "great speed defined for it" is decided by these numbers, not by the
// forwarded-port list.
//
// Turbo is the default (the same profile BackPack recommends). Balance is
// the light one for a small VPS; Aggressive buys the largest TCP buffers and
// batches for the lowest first-byte time; Throughput is the transfer profile
// (biggest stream buffers, used with the KCP throughput preset).

import "net"

type relayParams struct {
	// bufferSize is the read batch of a relay pipe. Larger batches mean
	// fewer frame headers and fewer syscalls per megabyte of user data.
	bufferSize int
	// socketBuffer is SO_RCVBUF/SO_SNDBUF asked of the TCP sockets the
	// tunnel owns (kernel may double/clamp it; asking is cheap).
	socketBuffer int
}

func relayParamsFor(tuning string) relayParams {
	switch tuning {
	case "balance":
		return relayParams{bufferSize: 16 * 1024, socketBuffer: 1 << 20}
	case "aggressive":
		return relayParams{bufferSize: 64 * 1024, socketBuffer: 32 << 20}
	case "throughput":
		return relayParams{bufferSize: 64 * 1024, socketBuffer: 32 << 20}
	default: // turbo
		return relayParams{bufferSize: 32 * 1024, socketBuffer: 8 << 20}
	}
}

// applySocketBuffers pushes the preset's buffer sizes onto a TCP socket the
// tunnel just accepted or dialed. Wrappers (lockedConn, TLS, upgradeListener)
// are unwrapped as far as the underlying *net.TCPConn; anything else is left
// to the kernel's defaults rather than failing the connection.
func applySocketBuffers(c net.Conn, tuning string) {
	p := relayParamsFor(tuning)
	if p.socketBuffer <= 0 {
		return
	}
	for i := 0; i < 4; i++ {
		switch v := c.(type) {
		case *net.TCPConn:
			_ = v.SetReadBuffer(p.socketBuffer)
			_ = v.SetWriteBuffer(p.socketBuffer)
			_ = v.SetNoDelay(true)
			return
		case *lockedConn:
			c = v.Conn
		case interface{ NetConn() net.Conn }:
			c = v.NetConn()
		case interface{ UnderlyingConn() net.Conn }:
			c = v.UnderlyingConn()
		default:
			return
		}
	}
}

// setTCPNoDelay is the user-facing socket's ONLY tuning. BackPack's
// performance docs keep so_pin_tcp=false: pinning SO_RCVBUF/SO_SNDBUF
// switches off the kernel's receive-buffer auto-tuning, which costs a
// large multiple of throughput on a fast uplink. The relay's copy buffer
// (relayParamsFor) is where the preset's size actually helps; the socket
// buffers are left to the kernel. Control carriers still use
// applySocketBuffers (they are tunnel-owned, not user-facing sockets).
func setTCPNoDelay(c net.Conn) {
	for i := 0; i < 4; i++ {
		switch v := c.(type) {
		case *net.TCPConn:
			_ = v.SetNoDelay(true)
			return
		case *lockedConn:
			c = v.Conn
		case interface{ NetConn() net.Conn }:
			c = v.NetConn()
		case interface{ UnderlyingConn() net.Conn }:
			c = v.UnderlyingConn()
		default:
			return
		}
	}
}
