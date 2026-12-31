package tunnel

// ---------------------------------------------------------------------------
// Stream relay: the real user-traffic path over the control channel.
//
// Topology (BackPack/BackHaul's "Iran ⇄ abroad" reverse case):
//
//	SERVER panel (Iran)                  CLIENT panel (abroad)
//	  public listener :8444                  real service :23664
//	        │  app                           │
//	        ▼                                 ▼
//	  tunnel stream  ──────────────────►  dial the map's Backend
//	                                       (or "127.0.0.1:<port>")
//
// ONLY the SERVER (listening) role binds forwarded ports; the CLIENT
// (dialing) role never binds one — it owns the control link and dials the
// backend the server's stream-open names. That is BackPack's portForwarder
// rule (`docs/architecture.md`: forward.go is server-side) and the bh-* wire
// already does exactly this. Binding the same ports on both halves made each
// half dial its OWN listener: an open frame produced another open frame,
// forever, and no user byte ever moved — the tunnel said "up", the ping was
// green, throughput stayed 0 B and the client timed out.
//
// Frame layout on the control channel (post-handshake):
//
//	[1 type] [4 stream] [4 len] [payload]
//
//	type 0x01 open     (4-byte source port): a stream begins; the id
//	                    multiplexes concurrent connections to one port
//	type 0x02 data     (payload):          bytes for that stream
//	type 0x03 close    (no payload):       the local side ended that stream
//	type 0x00 keepalive (no payload):      the 15s liveness beat
//	type 0x06 control   (JSON payload):    management frames (port deltas)
//
// The open frame carries the source port because that is the peer's resolver
// key: "my app connected to port P; relay P to whatever P maps to on your
// side". The separate stream id prevents two concurrent connections to the
// same port from overwriting each other in the relay registry.
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
)

// The multiplexed frame header: 1 type + 4 stream + 4 length.
const frameHeaderLen = 1 + 4 + 4

// maxFramePayload bounds one allocation in readFrame. A malicious peer can
// otherwise announce a multi-terabyte length and make the panel OOM before a
// frame has even been read.
const maxFramePayload = 1 << 20

// ErrFrameTooLarge is returned by readFrame for a peer that announced a
// payload above maxFramePayload. A data channel this wide is not our protocol.
var ErrFrameTooLarge = errors.New("tunnel frame is too large")

// streamErrorThrottle bounds how often a broken backend is written onto the
// row. A phone retrying a dead VLESS config can open dozens of connections a
// second; one WARNING + one DB write a minute per tunnel is plenty, and the
// row's last_error is exactly where the operator (and the Tunnels page) looks
// for "why is my client timing out while the panel says up".
var (
	streamErrorMu   sync.Mutex
	streamErrorLast = make(map[int]time.Time)
	streamClearLast = make(map[int]time.Time)
)

func reportStreamError(tunnelId int, format string, args ...any) {
	if tunnelId <= 0 {
		return
	}
	msg := fmt.Sprintf(format, args...)
	logger.Warning("tunnel", msg)
	streamErrorMu.Lock()
	if last, ok := streamErrorLast[tunnelId]; ok && time.Since(last) < time.Minute {
		streamErrorMu.Unlock()
		return
	}
	streamErrorLast[tunnelId] = time.Now()
	streamErrorMu.Unlock()
	if db := database.GetDB(); db != nil {
		_ = db.Model(&model.TunnelPair{}).Where("id = ?", tunnelId).
			Updates(map[string]any{
				"last_error":  msg,
				"updated_at":  time.Now().UnixMilli(),
			}).Error
	}
}

// preflightBackends is a one-shot check at engine start on the CLIENT half:
// this is the half that DIALS the map's Backend, so a port map with a blank
// backend silently becomes 127.0.0.1:<forwarded port> HERE. If nothing is
// listening there, the tunnel can be perfectly healthy and still refuse every
// forwarded connection — which is exactly what "up, green ping, timeout on
// the phone" looks like. Say it on the row before anyone tests a client.
func preflightBackends(t *model.TunnelPair) {
	if t == nil || t.Role != model.TunnelRoleClient {
		return
	}
	for _, m := range sortPorts(t) {
		if m.UDP {
			continue
		}
		backend := m.Backend
		if backend == "" {
			backend = fmt.Sprintf("127.0.0.1:%d", m.Local)
		}
		c, err := net.DialTimeout("tcp", backend, 500*time.Millisecond)
		if err == nil {
			_ = c.Close()
			continue
		}
		if m.Backend == "" {
			reportStreamError(t.Id,
				"tunnel %s: forwarded port %d has no Backend, so it falls back to %s — nothing is listening there on this half (%v). Route an inbound via this tunnel or set the map's Backend to the inbound's port",
				t.Name, m.Local, backend, err)
		} else {
			reportStreamError(t.Id,
				"tunnel %s: backend %s for forwarded port %d is not listening on this half (%v)",
				t.Name, backend, m.Local, err)
		}
	}
}

// clearStreamError clears a stale "backend unreachable" once a stream really
// reached its backend, again at most once a minute per tunnel.
func clearStreamError(tunnelId int) {
	if tunnelId <= 0 {
		return
	}
	streamErrorMu.Lock()
	if last, ok := streamClearLast[tunnelId]; ok && time.Since(last) < time.Minute {
		streamErrorMu.Unlock()
		return
	}
	streamClearLast[tunnelId] = time.Now()
	streamErrorMu.Unlock()
	if db := database.GetDB(); db != nil {
		_ = db.Model(&model.TunnelPair{}).Where("id = ?", tunnelId).
			Where("last_error LIKE ?", "%backend%").
			Updates(map[string]any{"last_error": ""}).Error
	}
}

// RemoteMapsHandler applies a PortDelta received over the control channel
// (forwarded-port changes, a whole spec, or a delete). It is set by the
// service layer, which owns the database writes; the tunnel package only
// moves bytes. The channel was authenticated by the tunnel token in
// performControl, so no second credential check happens here. See spec.go.
var RemoteMapsHandler func(tunnelID int, d PortDelta)

// streamReg is one control connection's stream state. The PUMP owns its read
// direction (it fans data frames out to registered connections); the LOCAL
// listeners own their connections' read direction (they push into the
// tunnel). The two meet in the reg's two tables:
//
//	remote: id -> the local connection a PEER-opened stream writes INTO
//	         (this end dialed the backend the peer's port maps to)
//	local:  id -> the local-listener connection whose bytes a peer-opened
//	         stream pulls FROM (parked until the peer's open arrives)
//
// One mutex guards both: a frame's fan-out and a listener's park never
// interleave on the same id, so there is no "the connection moved between
// the lookup and the write" race.
type streamReg struct {
	mu     sync.Mutex
	remote map[uint32]net.Conn // peer-opened: data frames write here
	local  map[uint32]net.Conn // listener-opened: open frames read here
	// halfClosed counts the ended DIRECTIONS of a stream. One is a local
	// read EOF (we sent a half-close); two means the peer's read side ended
	// too, so nothing can arrive in either direction and the registry can
	// drop the id. A bare frameTCPClose skipped this and killed the answer.
	halfClosed map[uint32]int
	// closed remembers ids the peer explicitly killed while our backend
	// dial was still in flight, so a racing putRemote cannot resurrect a
	// dead stream into the registry.
	closed  map[uint32]time.Time
	writers map[uint32]*streamWriter
	next    uint32 // monotonically increasing stream id
}

// streamWriter is ONE forwarded connection's ordered output queue. Frames
// for a stream must be written in the order the pump read them, but writing
// them in the pump itself let a single stalled socket stop the reader for
// EVERY stream and for the keepalive/pong frames the panel's ping needs.
// BackPack gives each user connection its own smux stream and two relay
// goroutines (internal/plain/core/relay.go); this is the frame-protocol
// equivalent of that isolation.
type streamWriter struct {
	q    chan []byte
	done chan struct{}
}

func newStreamReg() *streamReg {
	return &streamReg{
		remote:     map[uint32]net.Conn{},
		local:      map[uint32]net.Conn{},
		halfClosed: map[uint32]int{},
		closed:     map[uint32]time.Time{},
		writers:    map[uint32]*streamWriter{},
	}
}

// nextStreamID mints a stream identifier. It deliberately never wraps and
// never reuses the previous id: the peer may still hold a lingering reference
// to an id that was just closed, and reusing it would deliver data to the
// wrong stream.
func (r *streamReg) nextStreamID() uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := r.next
	r.next++
	return id
}

func (r *streamReg) putRemote(id uint32, c net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.remote[id] = c
}

func (r *streamReg) getRemote(id uint32) (net.Conn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.remote[id]
	return c, ok
}

func (r *streamReg) putLocal(id uint32, c net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.local[id] = c
}

func (r *streamReg) getLocal(id uint32) (net.Conn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.local[id]
	return c, ok
}

func (r *streamReg) drop(id uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.remote, id)
	delete(r.local, id)
	delete(r.halfClosed, id)
	if w := r.writers[id]; w != nil {
		delete(r.writers, id)
		close(w.done)
	}
}

// enqueue hands one payload to the stream's own writer. A full queue means
// THAT connection is not draining: reject its frame (and let the caller kill
// just that stream) instead of making every other stream wait for it.
func (r *streamReg) enqueue(id uint32, c net.Conn, payload []byte, onDead func()) bool {
	r.mu.Lock()
	_, dead := r.closed[id]
	if dead {
		r.mu.Unlock()
		return false
	}
	w := r.writers[id]
	if w == nil {
		w = &streamWriter{q: make(chan []byte, 32), done: make(chan struct{})}
		r.writers[id] = w
		go func() {
			for {
				select {
				case <-w.done:
					return
				case p := <-w.q:
					if writeAllConnTimed(c, p) != nil {
						onDead()
						return
					}
				}
			}
		}()
	}
	// Held under the same mutex as markClosed/drop, so a stopped writer
	// cannot race a queued payload into a dead stream.
	defer r.mu.Unlock()
	select {
	case w.q <- payload:
		return true
	default:
		return false
	}
}

// markClosed is an explicit kill: no later dial may register this id again.
func (r *streamReg) markClosed(id uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed == nil {
		r.closed = map[uint32]time.Time{}
	}
	r.closed[id] = time.Now()
	// Bounded: a busy tunnel opens thousands of streams, and a dead id
	// only has to outlive the dial that was in flight when it died.
	if len(r.closed) > 4096 {
		for k, at := range r.closed {
			if time.Since(at) > time.Minute {
				delete(r.closed, k)
			}
		}
	}
	delete(r.remote, id)
	delete(r.local, id)
	delete(r.halfClosed, id)
	if w := r.writers[id]; w != nil {
		delete(r.writers, id)
		close(w.done)
	}
}

// putRemoteIfLive registers a dialed backend unless the stream was killed
// while the dial was in flight. The caller closes the conn on false.
func (r *streamReg) putRemoteIfLive(id uint32, c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dead := r.closed[id]; dead {
		return false
	}
	r.remote[id] = c
	return true
}

// markHalfClose records one ended direction (ours or the peer's) and reports
// whether BOTH are gone, in which case the caller closes the conn it owns.
func (r *streamReg) markHalfClose(id uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.halfClosed[id]++
	return r.halfClosed[id] >= 2
}

// streamDone reports whether both directions of a stream have ended and the
// registry entry is gone, so a relay's deferred close cannot kill the answer
// that is still being delivered to its socket.
func (r *streamReg) streamDone(id uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.halfClosed[id] >= 2
}

// connFor returns whichever side of the stream this end holds.
func (r *streamReg) connFor(id uint32) net.Conn {
	if c, ok := r.getLocal(id); ok {
		return c
	}
	c, _ := r.getRemote(id)
	return c
}

// closeWriteConn propagates a directional EOF when the concrete connection
// can express one. BackPack's FinishDirection does the same and falls back
// to a full close only for transports that cannot represent half-close; here
// the fallback is to leave the conn to the peer's explicit close, because
// closing both would throw away the response we are trying to deliver.
func closeWriteConn(c net.Conn) bool {
	if c == nil {
		return false
	}
	for i := 0; i < 4; i++ {
		switch v := c.(type) {
		case interface{ CloseWrite() error }:
			return v.CloseWrite() == nil
		case *lockedConn:
			c = v.Conn
		case interface{ NetConn() net.Conn }:
			c = v.NetConn()
		case interface{ UnderlyingConn() net.Conn }:
			c = v.UnderlyingConn()
		default:
			return false
		}
	}
	return false
}

// writeAllConn is BackPack's writeAll: a Write is allowed to consume fewer
// bytes than it was handed, and silently dropping the tail of a TLS record
// is a handshake that never completes.
// writeAllConnTimed bounds ONE stream's write. A socket that has stopped
// reading cannot hold the tunnel's reader (or its own writer goroutine)
// forever: after the deadline the stream is killed with a close frame, and
// the other streams keep flowing. BackPack's SetWriteDeadline on `announce`
// and its per-connection relay goroutines express the same rule.
const streamWriteTimeout = 10 * time.Second

func writeAllConnTimed(c net.Conn, p []byte) error {
	if d, ok := c.(interface{ SetWriteDeadline(time.Time) error }); ok {
		if err := d.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
			return err
		}
		defer d.SetWriteDeadline(time.Time{})
	}
	return writeAllConn(c, p)
}

func writeAllConn(c net.Conn, p []byte) error {
	for len(p) > 0 {
		n, err := c.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

// ---------------------------------------------------------------------------
// Frame primitive: the one write/read pair both the keepalive and the stream
// pipes use, so the channel's framing has a single owner.
// ---------------------------------------------------------------------------

// writeFrame writes [type][stream][len][payload]. Connections that implement
// frameWriter get the header and payload delivered as one atomic write (one
// WebSocket message, or one stream write for TCP/TLS), so two goroutines
// (keepalive and stream pipes) can never interleave a frame. The fallback is
// one combined Write on the raw conn, plus the package-level safety mutex for
// connections that do not provide a whole-frame writer.
type frameWriter interface {
	WriteFrame(hdr []byte, payload []byte) error
}

var defaultWriteMu sync.Mutex

func writeFrame(c net.Conn, typ byte, stream uint32, payload []byte) error {
	hdr := make([]byte, frameHeaderLen)
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:5], stream)
	binary.BigEndian.PutUint32(hdr[5:9], uint32(len(payload)))

	if fw, ok := c.(frameWriter); ok {
		return fw.WriteFrame(hdr, payload)
	}
	defaultWriteMu.Lock()
	defer defaultWriteMu.Unlock()
	frame := make([]byte, 0, len(hdr)+len(payload))
	frame = append(frame, hdr...)
	frame = append(frame, payload...)
	_, err := c.Write(frame)
	return err
}

// readFrame reads one frame. An io.EOF (control channel ended) propagates so
// the pump tears the tunnel down; a short read mid-frame is a broken peer,
// which the caller treats the same way.
func readFrame(c net.Conn) (byte, uint32, []byte, error) {
	hdr := make([]byte, frameHeaderLen)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return 0, 0, nil, err
	}
	typ := hdr[0]
	stream := binary.BigEndian.Uint32(hdr[1:5])
	length := binary.BigEndian.Uint32(hdr[5:9])
	if length > maxFramePayload {
		return typ, stream, nil, fmt.Errorf("%w: %d", ErrFrameTooLarge, length)
	}
	if length == 0 {
		return typ, stream, nil, nil
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c, payload); err != nil {
		return typ, stream, nil, err
	}
	return typ, stream, payload, nil
}

// ---------------------------------------------------------------------------
// The pump's read direction: fan in-coming frames to the local side.
// ---------------------------------------------------------------------------

// pumpFrames is the control channel's reader: one loop, every frame, until
// the channel dies. A keepalive stamps the freshness gauge; an open makes
// this end dial the backend the stream's source port names (a REMOTE stream
// the peer opened for us); a data frame is written into that stream's local
// connection; a close tears the stream down.
//
// This is the relay's "receive" half. The "send" half is the local-listener
// side below: each accepted connection pushes its bytes into the tunnel as
// data frames under its own port's id.
func pumpFrames(ctx context.Context, c net.Conn, t *model.TunnelPair, reg *streamReg, h *handle) {
	for {
		if ctx.Err() != nil {
			return
		}
		typ, id, payload, err := readFrame(c)
		if err != nil {
			return // control channel ended: tear the tunnel down
		}
		// Any frame — keepalive, ping, data — is proof of life. Stamping
		// here (rather than only on keepalive) is what makes an idle-but-
		// healthy link read as alive even while the pool sits quiet.
		atomic.StoreInt64(&h.lastByte, time.Now().UnixNano())
		switch typ {
		case framePing:
			// Echo the timestamp verbatim: the peer measures the round trip.
			_ = writeFrame(c, framePong, id, payload)
		case framePong:
			if len(payload) == 8 {
				sent := int64(binary.BigEndian.Uint64(payload))
				if ms := (time.Now().UnixNano() - sent) / int64(time.Millisecond); ms >= 0 && ms < 60000 {
					atomic.StoreInt64(&h.rttMs, ms)
				}
			}
		case frameKeepalive:
		case frameControl:
			// A management delta from the peer (today: forwarded-port
			// changes). Applied in a goroutine: the handler writes the
			// row and restarts this end's engine, and neither may stall
			// the pump that is reading the channel it arrived on.
			// Deltas are idempotent merges, so two racing applications
			// converge to the same maps.
			var delta PortDelta
			if err := json.Unmarshal(payload, &delta); err != nil {
				logger.Warning("tunnel", t.Name, "malformed control frame from peer")
				continue
			}
			if RemoteMapsHandler != nil {
				go RemoteMapsHandler(t.Id, delta)
			}
		case frameTCPOpen:
			// The peer opened a stream. Its payload is the source PORT;
			// the frame's stream id is only a multiplexing key. Resolve the
			// backend from the port against THIS end's map and dial it.
			// The SERVER owns the listeners, so an open arriving there is a
			// misconfigured/looping peer: refuse it instead of dialing our
			// own listener and starting an open-frame storm.
			if t.Role == model.TunnelRoleServer {
				logger.Warning("tunnel", t.Name, "server half refused a stream open from the peer")
				_ = writeFrame(c, frameTCPClose, id, nil)
				continue
			}
			if len(payload) != 4 {
				logger.Warning("tunnel", t.Name, "received malformed stream open")
				continue
			}
			port := binary.BigEndian.Uint32(payload)
			// BackPack moves `announce` into the CONNECTION's own goroutine for
			// exactly this reason (internal/server/transport/muxsession.go):
			// a dial or a write that waits in the pairing loop throttles every
			// other connection on that session. Our pump is the pairing loop
			// for ALL streams, so the backend dial must never sit in it — not
			// even for the 5s DialTimeout.
			go func(id uint32, port uint32) {
				backend := resolveBackend(t, port)
				if backend == "" {
					// Tell the peer the stream is dead: without this, its local
					// app would wait for a response that never arrives. Log it —
					// this used to be a silent close, and a port that maps to
					// nothing on this end looked exactly like a dead tunnel.
					reportStreamError(t.Id, "tunnel %s: no backend mapped for forwarded port %d on this half (stream %d)", t.Name, port, id)
					_ = writeFrame(c, frameTCPClose, id, nil)
					return
				}
				backendConn, derr := net.DialTimeout("tcp", backend, 5*time.Second)
				if derr != nil {
					reportStreamError(t.Id, "tunnel %s: backend %s (forwarded port %d) is not reachable: %v — the forwarded connection was refused", t.Name, backend, port, derr)
					_ = writeFrame(c, frameTCPClose, id, nil)
					return
				}
				if ctx.Err() == nil && reg.putRemoteIfLive(id, backendConn) {
					clearStreamError(t.Id)
				} else {
					backendConn.Close()
					return
				}
				// Pipe backend -> tunnel: the backend's answers cross back to the
				// peer as data frames under the same id.
				go func(id uint32, bc net.Conn) {
					// Each backend owns its read buffer. The old shared buffer
					// let two concurrent streams overwrite each other's bytes.
					buf := make([]byte, relayParamsFor(t.Tuning).bufferSize)
					for {
						if ctx.Err() != nil {
							bc.Close()
							return
						}
						n, rerr := bc.Read(buf)
						if n > 0 {
							atomic.AddInt64(&h.bytesDown, int64(n))
							if werr := writeFrame(c, frameTCPData, id, buf[:n]); werr != nil {
								bc.Close()
								return
							}
						}
						if rerr != nil {
							// A clean EOF is ONE direction, not the end of the
							// session: the peer may still be sending bytes that
							// belong to this backend. Announce the directional
							// EOF and keep the write side registered for them.
							// BackPack issue #58, finding 3.
							clean := errors.Is(rerr, io.EOF) || errors.Is(rerr, net.ErrClosed)
							if clean {
								_ = writeFrame(c, frameTCPHalfClose, id, nil)
								if reg.markHalfClose(id) {
									bc.Close()
									reg.drop(id)
								}
							} else {
								_ = writeFrame(c, frameTCPClose, id, nil)
								bc.Close()
								reg.drop(id)
							}
							return
						}
					}
				}(id, backendConn)
			}(id, port)
		case frameTCPData:
			// A data frame arriving from the PEER is either the peer's
			// backend's answer to a stream WE opened as the listener (it lands
			// in the local connection parked under this id), or the PEER's own
			// client bytes for a stream whose backend WE dialed (they land in
			// the backend connection registered under remote). The old lookup
			// only ever checked the parked side, so on the backend-dialing end
			// every client byte — an SSH client's KEXINIT, a browser's request
			// line — was silently discarded: the banner made it through and
			// the session froze right after it.
			conn, ok := reg.getLocal(id)
			if !ok {
				conn, ok = reg.getRemote(id)
			}
			if !ok {
				continue
			}
			if len(payload) > 0 {
				atomic.AddInt64(&h.bytesDown, int64(len(payload)))
				onDead := func() {
					// End ONLY this stream, on both sides: the peer's
					// backend must not leak, and the pump's reader must
					// never stop for one wedged connection.
					reg.markClosed(id)
					conn.Close()
					_ = writeFrame(c, frameTCPClose, id, nil)
				}
				if !reg.enqueue(id, conn, payload, onDead) {
					onDead()
				}
			}
		case frameTCPHalfClose:
			// The peer's read side ended: it will send no more data for this
			// id, but it can still RECEIVE ours. Propagate EOF into the conn
			// we write into (CloseWrite) without closing the other direction.
			// Only after both directions are done is the registry released.
			if conn, ok := reg.getLocal(id); ok {
				_ = closeWriteConn(conn)
				if reg.markHalfClose(id) {
					conn.Close()
					reg.drop(id)
				}
			} else if conn, ok := reg.getRemote(id); ok {
				_ = closeWriteConn(conn)
				if reg.markHalfClose(id) {
					conn.Close()
					reg.drop(id)
				}
			}
		case frameTCPClose:
			// The peer ended its side of a stream: close whichever connection
			// this end holds for the id — the parked local one (we were the
			// listener) or the dialed backend (the peer was the listener). The
			// old lookup only closed the parked side, so on the backend-dialing
			// end the backend connection leaked and its registry entry stayed
			// behind forever.
			if conn, ok := reg.getLocal(id); ok {
				conn.Close()
				reg.markClosed(id)
			} else if conn, ok := reg.getRemote(id); ok {
				conn.Close()
				reg.markClosed(id)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// The local-listener side: bind the map's ports, park each accepted
// connection, and push its bytes into the tunnel as data frames.
// ---------------------------------------------------------------------------

// serverLink is one settled control connection on a SERVER half. A generation
// (the forwarded-port listeners) outlives any single control connection:
// BackPack's docs/architecture.md calls this out explicitly ("generation
// outlives kharej, no port re-bound"). currentLink is therefore a lookup, not
// a captured conn: a listener accepts user traffic against WHICHEVER control
// link is live at that instant, and never re-binds its ports on reconnect.
type serverLink struct {
	ctx  context.Context
	conn net.Conn
	reg  *streamReg
}

// linkLookup answers the server listeners' "who is the peer right now?"
// question. Nil means no settled control link yet.
type linkLookup func() *serverLink

// startLocalListeners is the fixed-link form (tests and one-shot callers).
func startLocalListeners(ctx context.Context, t *model.TunnelPair, c net.Conn, reg *streamReg, h *handle) {
	link := &serverLink{ctx: ctx, conn: c, reg: reg}
	startServerListeners(ctx, t, h, func() *serverLink { return link })
}

// startServerListeners binds the SERVER half's forwarded-port listeners ONCE
// for the engine's lifetime, and for each accepted connection opens the
// matching stream on the CURRENT control channel. A bind failure (the port
// is taken) logs and skips that row; it does not take the whole tunnel down.
//
// The send half of one stream: relayLocalTCP opens the stream (writeFrame
// open), pushes the local connection's bytes as data frames, and parks the
// connection in the reg so the pump's receive half can write the PEER'S
// answers back into it when the peer's data frames for this id arrive.
func startServerListeners(ctx context.Context, t *model.TunnelPair, h *handle, current linkLookup) {
	// BackPack's portForwarder is SERVER-side only. The client half has no
	// user-facing listeners: it dials whatever backend the server's open
	// frame names. Binding here too is what closed the loop on itself.
	if t.Role == model.TunnelRoleClient {
		return
	}
	for _, m := range sortPorts(t) {
		listener, err := bindLocalListener(m)
		if err != nil {
			logger.Warning("tunnel", t.Name, "local listener on port", m.Local, "failed:", err)
			continue
		}
		go func(m model.TunnelPortMap, ln net.Listener) {
			defer ln.Close()
			// The accept loop blocks in Accept knowing nothing about the
			// handle's context. Without this, a delete/disable/edit left
			// the forwarded-port listener bound forever and the next
			// create answered "port 8444 is already in use" even though
			// the tunnel row was gone. StopOne waits for the engine's
			// done, so this close happens BEFORE a new save validates.
			go func() {
				<-ctx.Done()
				ln.Close()
			}()
			for {
				conn, err := ln.Accept()
				if err != nil {
					return // listener closed: the tunnel is down
				}
				link := current()
				if link == nil || link.conn == nil || link.reg == nil {
					// The peer has not settled (or is between links). A
					// connection cannot be relayed anywhere: fail it fast
					// instead of parking it on a dead control channel.
					conn.Close()
					continue
				}
				// The inbound's traffic crosses THIS socket into the tunnel:
				// NoDelay only, leaving socket-buffer autotuning to the
				// kernel (BackPack's so_pin_tcp=false).
				setTCPNoDelay(conn)
				// Each accepted connection relays in its OWN goroutine. The
				// old synchronous call served one connection at a time per
				// port: while the first client sat in its read loop (a
				// half-open SSH session is enough), every later connection
				// queued in the kernel and starved — the port looked up but
				// nothing flowed. The link's own context ends the relay when
				// THAT control connection dies, not only at engine teardown.
				if m.UDP {
					go relayLocalUDP(link.ctx, t, link.conn, link.reg, h, conn, uint32(m.Local))
					continue
				}
				go relayLocalTCP(link.ctx, t, link.conn, link.reg, h, conn, uint32(m.Local))
			}
		}(m, listener)
	}
}

// bindLocalListener opens the role's local socket for one map row: UDP rows
// use a datagram listener, TCP rows a TCP one. The listen address is the row's
// Local port on all interfaces — a forwarded port must be reachable, which is
// the whole point of the tunnel.
func bindLocalListener(m model.TunnelPortMap) (net.Listener, error) {
	addr := fmt.Sprintf(":%d", m.Local)
	if m.UDP {
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return nil, err
		}
		return udpListener{pc: pc}, nil
	}
	return net.Listen("tcp", addr)
}

// relayLocalTCP is one accepted connection: open its stream, park it for the
// pump's receive half, then push its bytes into the tunnel. The stream's id
// is this listener's port — the peer's resolver key.
func relayLocalTCP(ctx context.Context, t *model.TunnelPair, c net.Conn, reg *streamReg, h *handle, local net.Conn, port uint32) {
	id := reg.nextStreamID()
	// NOT an unconditional deferred full close: on a clean EOF we
	// half-close the socket so the peer's answer can still be written back
	// into it by the pump. Only an abrupt end (ctx cancel, write failure,
	// non-EOF read error) closes the socket from here.
	halfClosedLocal := false
	defer func() {
		if !halfClosedLocal {
			local.Close()
		}
	}()
	// Park FIRST, then write the open frame: a peer data frame that races in
	// between the open and the park still finds the connection registered,
	// so no byte is lost to the ordering. The open is written second because
	// it is the frame that tells the peer "this id is live"; the park is
	// local and immediate.
	reg.putLocal(id, local)
	// The peer resolves the backend from the source PORT, not from the
	// internal stream id. The id only multiplexes concurrent connections.
	if err := writeFrame(c, frameTCPOpen, id, portBytes(port)); err != nil {
		reg.drop(id)
		return
	}
	// The receive direction (peer's answers into `local`) is the pump's job:
	// its data frames for id write into the parked connection. This side
	// only pushes local bytes out and blocks until the stream ends.
	buf := make([]byte, relayParamsFor(t.Tuning).bufferSize)
	for {
		if ctx.Err() != nil {
			return
		}
		n, rerr := local.Read(buf)
		if n > 0 {
			atomic.AddInt64(&h.bytesUp, int64(n))
			if werr := writeFrame(c, frameTCPData, id, buf[:n]); werr != nil {
				return // control channel dead: tear down
			}
		}
		if rerr != nil {
			// A clean EOF from the user is a directional EOF: it only says
			// "I am done sending", not "close the whole session". Many TLS /
			// VLESS clients half-close and then wait for the response; the
			// old frameTCPClose closed that response direction on the peer
			// and the client saw an empty answer -> timeout. BackPack #58.
			clean := errors.Is(rerr, io.EOF) || errors.Is(rerr, net.ErrClosed)
			if clean {
				halfClosedLocal = true
				// Do NOT CloseWrite our own socket: CloseWrite shuts down
				// the socket's WRITE side, and that is exactly the side the
				// peer's answer needs. The peer propagates this EOF to its
				// backend; our socket stays writable until the peer's own
				// frameTCPHalfClose arrives.
				_ = writeFrame(c, frameTCPHalfClose, id, nil)
				if reg.markHalfClose(id) {
					local.Close()
					reg.drop(id)
				}
			} else {
				_ = writeFrame(c, frameTCPClose, id, nil)
				reg.drop(id)
			}
			return
		}
	}
}

// udpListener adapts a UDP PacketConn to the Listener interface the accept
// loop expects. Each "accept" is one peer's datagram stream: the relay keys a
// UDP stream on (local port, peer address), so the listener hands back a
// per-peer fake connection.
type udpListener struct{ pc net.PacketConn }

func (l udpListener) Accept() (net.Conn, error) {
	buf := make([]byte, 64*1024)
	_, addr, err := l.pc.ReadFrom(buf)
	if err != nil {
		return nil, err
	}
	return &udpPeer{pc: l.pc, addr: addr}, nil
}

func (l udpListener) Close() error   { return l.pc.Close() }
func (l udpListener) Addr() net.Addr { return l.pc.LocalAddr() }

// udpPeer is one peer's datagram stream: the "connection" a UDP relay pipe
// reads/writes. Its Read/Write go to and from that peer's address.
type udpPeer struct {
	pc   net.PacketConn
	addr net.Addr
}

func (p *udpPeer) Read(b []byte) (int, error) {
	n, _, err := p.pc.ReadFrom(b)
	return n, err
}
func (p *udpPeer) Write(b []byte) (int, error)        { return p.pc.WriteTo(b, p.addr) }
func (p *udpPeer) Close() error                       { return nil }
func (p *udpPeer) LocalAddr() net.Addr                { return p.pc.LocalAddr() }
func (p *udpPeer) RemoteAddr() net.Addr               { return p.addr }
func (p *udpPeer) SetDeadline(t time.Time) error      { return p.pc.SetDeadline(t) }
func (p *udpPeer) SetReadDeadline(t time.Time) error  { return p.pc.SetReadDeadline(t) }
func (p *udpPeer) SetWriteDeadline(t time.Time) error { return p.pc.SetWriteDeadline(t) }

// relayLocalUDP is one peer's datagram stream: it opens the stream under the
// listener's port id and pushes datagrams in as data frames. UDP has no
// clean "close" — the stream ends when the control channel dies or the peer
// stops sending, both of which end this loop.
func relayLocalUDP(ctx context.Context, t *model.TunnelPair, c net.Conn, reg *streamReg, h *handle, local net.Conn, port uint32) {
	id := reg.nextStreamID()
	reg.putLocal(id, local)
	if err := writeFrame(c, frameTCPOpen, id, portBytes(port)); err != nil {
		reg.drop(id)
		return
	}
	buf := make([]byte, 64*1024)
	for {
		if ctx.Err() != nil {
			return
		}
		n, rerr := local.Read(buf)
		if n > 0 {
			atomic.AddInt64(&h.bytesUp, int64(n))
			if werr := writeFrame(c, frameTCPData, id, buf[:n]); werr != nil {
				return
			}
		}
		if rerr != nil {
			_ = writeFrame(c, frameTCPClose, id, nil)
			reg.drop(id)
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Map lookups.
// ---------------------------------------------------------------------------

// portBytes encodes the source port carried by a stream-open frame.
func portBytes(port uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, port)
	return b
}

// resolveBackend answers "which local backend does source port P reach" on
// the CLIENT half: the first row whose Local is P. A blank backend means
// the client's own loopback on that port; no match is a nil answer (the
// stream's bytes have nowhere to go here and are dropped). The server half
// never calls this — it owns the listeners instead.
func resolveBackend(t *model.TunnelPair, port uint32) string {
	maps, _ := t.ForwardedPortsJSON()
	for _, m := range maps {
		if uint32(m.Local) == port {
			if m.Backend != "" {
				return m.Backend
			}
			return fmt.Sprintf("127.0.0.1:%d", port)
		}
	}
	return ""
}

// sortPorts returns the map's rows deduped by (Local, UDP) in ascending
// order, so a restart rebinds the same local listeners in the same
// order. TCP and UDP on one port are independent listeners; deduping by
// Local alone silently dropped the second protocol's listener.
func sortPorts(t *model.TunnelPair) []model.TunnelPortMap {
	maps, _ := t.ForwardedPortsJSON()
	type portKey struct {
		local int
		udp   bool
	}
	seen := map[portKey]bool{}
	out := make([]model.TunnelPortMap, 0, len(maps))
	for _, m := range maps {
		k := portKey{m.Local, m.UDP}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Local < out[j].Local })
	return out
}

// The handle's byte gauges: the relay pipes increment these; the watchdog
// and the dashboard read them through the handle's atomic accessors. They
// are declared here (the relay's package) and accessed by the manager.
// (The handle struct itself is in manager.go; these are the fields it
// carries — kept as named references so a rename of either side is a
// single-file change.)
var _ = atomic.AddInt64
