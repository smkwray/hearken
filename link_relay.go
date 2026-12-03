package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"syscall"
	"time"
)

const (
	loopIP           = "127.0.0.1"
	loopBuffer       = 4096
	peerHandshake    = 2 * time.Second
	peerWriteTimeout = 5 * time.Second
	linkMismatch     = "Peer is not encrypted or has a different pairing code."
)

type linkPolicy struct {
	bind      string
	encrypted bool
	key       [32]byte
}

func address(ip string, port int) string { return net.JoinHostPort(ip, strconv.Itoa(port)) }

func (p linkPolicy) listen(ctx context.Context, port int) (net.Listener, error) {
	lc := net.ListenConfig{}
	return lc.Listen(ctx, "tcp4", address(p.bind, port))
}

func (p linkPolicy) dial(ctx context.Context, target string) (net.Conn, error) {
	d := net.Dialer{Timeout: peerHandshake, KeepAlive: 10 * time.Second}
	if p.bind != "" && p.bind != "0.0.0.0" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(p.bind)}
	}
	return d.DialContext(ctx, "tcp4", target)
}

func (p linkPolicy) protect(c net.Conn, first bool, channel string) (net.Conn, error) {
	if !p.encrypted {
		return c, nil
	}
	return confirmLink(c, p.key, first, channel, peerHandshake)
}

func loopOptions(_, _ string, c syscall.RawConn) error {
	var optErr error
	if err := c.Control(func(fd uintptr) { optErr = setLoopBuffers(fd) }); err != nil {
		return err
	}
	return optErr
}

func loopListen(ctx context.Context, port int) (net.Listener, error) {
	lc := net.ListenConfig{Control: loopOptions}
	return lc.Listen(ctx, "tcp4", address(loopIP, port))
}

func loopDial(ctx context.Context, target string) (net.Conn, error) {
	d := net.Dialer{Timeout: peerHandshake, Control: loopOptions}
	c, err := d.DialContext(ctx, "tcp4", target)
	if err == nil {
		err = tuneLoop(c)
		if err != nil {
			c.Close()
		}
	}
	return c, err
}

// Some TCP stacks reset sizing during the handshake for local endpoints.
// Reapply the limits to the connected socket before any forwarding.
func tuneLoop(c net.Conn) error {
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		return err
	}
	return loopOptions("", "", rc)
}

func (r role) publicPort() int {
	if r == roleHostCapServe || r == roleClientPlayDial {
		return hearPort
	}
	return talkPort
}

func (r role) childPort() int { return r.publicPort() + 100 }

func (r role) host() bool  { return r == roleHostCapServe || r == roleHostPlayServe }
func (r role) plays() bool { return r == roleHostPlayServe || r == roleClientPlayDial }

func (r role) supported(goos string) bool {
	if goos == "darwin" {
		return r != roleClientCapDial
	}
	return !r.host()
}

func (r role) channel() string {
	if r.publicPort() == hearPort {
		return "hear"
	}
	return "talk"
}

type audioRelay struct {
	role
	policy    linkPolicy
	listener  net.Listener
	target    string
	sendKB    int
	readLimit time.Duration
}

func (r role) openRelay(ctx context.Context, p linkPolicy, c Config) (audioRelay, error) {
	a := audioRelay{
		role: r, policy: p, sendKB: c.SndBufKB,
		readLimit: time.Duration(peerTimeoutUs(c)) * time.Microsecond,
	}
	var err error
	if r.host() {
		a.listener, err = p.listen(ctx, r.publicPort())
		a.target = address(loopIP, r.childPort())
	} else {
		a.listener, err = loopListen(ctx, r.childPort())
		a.target = address(c.PeerIP, r.publicPort())
	}
	return a, err
}

type relayStats struct {
	bytes, frames int64
	sendBuffer    int
	maxWrite      time.Duration
	side          string
	err           error
}

// The capture worker submits at most one block and waits for its acknowledgement.
// On Darwin, TCP may grow even an explicitly sized receive buffer on loopback.
// The acknowledgement keeps that buffer from masking a blocked public writer.
func readCaptureBlock(c net.Conn, buf []byte) ([]byte, error) {
	n, err := c.Read(buf)
	if n == 0 && err != nil {
		return nil, err
	}
	if n < 2 {
		if _, err := io.ReadFull(c, buf[n:2]); err != nil {
			return nil, err
		}
		n = 2
	}
	size := int(binary.BigEndian.Uint16(buf[:2]))
	if size <= 0 || size > len(buf)-2 || n > size+2 {
		return nil, errors.New("invalid capture block length")
	}
	if _, err := io.ReadFull(c, buf[n:size+2]); err != nil {
		return nil, err
	}
	return buf[2 : size+2], nil
}

func (s relayStats) reason() string {
	switch {
	case errors.Is(s.err, io.EOF):
		return s.side + " EOF"
	case s.err == nil:
		return "closed"
	default:
		return s.side + " " + s.err.Error()
	}
}

// The audio stream only carries payload toward the player. A read in the reverse
// direction observes that endpoint closing even when there are no audio writes.
func relayAudio(ctx context.Context, source, dest net.Conn, sourceSide, destSide string,
	readLimit time.Duration, sealed, fromCapture bool) relayStats {
	stop := context.AfterFunc(ctx, func() { source.Close(); dest.Close() })
	defer stop()
	reverse := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := dest.Read(b[:])
		if err == nil {
			err = errors.New("unexpected reverse audio data")
		}
		reverse <- err
		source.Close()
		dest.Close()
	}()
	s := relayStats{side: sourceSide}
	var buf [frameMax + 2]byte
	for {
		if readLimit > 0 {
			source.SetReadDeadline(time.Now().Add(readLimit))
		}
		var payload []byte
		var err error
		if fromCapture {
			payload, err = readCaptureBlock(source, buf[:])
		} else {
			var n int
			n, err = source.Read(buf[:frameMax])
			payload = buf[:n]
		}
		if len(payload) != 0 {
			before := time.Now()
			dest.SetWriteDeadline(before.Add(peerWriteTimeout))
			werr := writeLink(dest, payload)
			s.maxWrite = max(s.maxWrite, time.Since(before))
			if werr != nil {
				s.side, s.err = destSide, werr
				break
			}
			s.bytes += int64(len(payload))
			if sealed {
				s.frames++
			}
			if fromCapture {
				source.SetWriteDeadline(time.Now().Add(peerWriteTimeout))
				if err := writeLink(source, []byte{1}); err != nil {
					s.err = err
					break
				}
			}
		}
		if err != nil {
			s.err = err
			break
		}
	}
	observedForward := false
	select {
	case err := <-reverse:
		s.side, s.err = destSide, err
		observedForward = true
	default:
	}
	source.Close()
	dest.Close()
	if !observedForward {
		<-reverse
	}
	if ctx.Err() != nil {
		s.side, s.err = "bridge", ctx.Err()
	}
	return s
}

func (r audioRelay) connect(ctx context.Context, accepted net.Conn, ready func(bool)) (stats relayStats, authErr error) {
	var peer, child net.Conn
	if r.host() {
		peer = accepted
	} else {
		child = accepted
		if err := tuneLoop(child); err != nil {
			return relayStats{side: "child socket buffer", err: err}, nil
		}
		var err error
		peer, err = r.policy.dial(ctx, r.target)
		if err != nil {
			return relayStats{side: "peer dial", err: err}, nil
		}
		defer peer.Close()
	}
	tcp := peer.(*net.TCPConn)
	if !r.plays() {
		if err := tcp.SetWriteBuffer(max(4, min(128, r.sendKB)) * 1024); err != nil {
			return relayStats{side: "peer send buffer", err: err}, nil
		}
		rc, err := tcp.SyscallConn()
		if err != nil {
			return relayStats{side: "peer send buffer", err: err}, nil
		}
		var effective int
		var optErr error
		if err = rc.Control(func(fd uintptr) { effective, optErr = effectiveSendBuffer(fd) }); err != nil {
			return relayStats{side: "peer send buffer", err: err}, nil
		}
		if optErr != nil {
			return relayStats{side: "peer send buffer", err: optErr}, nil
		}
		defer func() { stats.sendBuffer = effective }()
	}
	if err := tcp.SetKeepAlivePeriod(10 * time.Second); err != nil {
		return relayStats{side: "peer keepalive", err: err}, nil
	}
	stop := context.AfterFunc(ctx, func() { peer.Close() })
	defer stop()
	// In the encrypted mode, dialing a local player comes after the key
	// confirmation. A client player may already be waiting on its local socket.
	pc, err := r.policy.protect(peer, r.plays(), r.channel())
	if err != nil {
		return relayStats{side: "peer handshake", err: err}, err
	}
	if r.host() {
		child, err = r.connectChild(ctx)
		if err != nil {
			return relayStats{side: "child dial", err: err}, nil
		}
		defer child.Close()
	}
	ready(true)
	defer ready(false)
	// net's TCP dial/accept paths default to TCP_NODELAY on both relay sockets.
	// Capture/play children also default to NODELAY where they send data.
	if r.plays() {
		return relayAudio(ctx, pc, child, "peer", "child", r.readLimit, r.policy.encrypted, false), nil
	}
	return relayAudio(ctx, child, pc, "child", "peer", 0, r.policy.encrypted, true), nil
}

// The relay may be ready a little before its player or capture helper has opened
// the local socket. Wait only for that startup window; never buffer audio in Go.
func (r audioRelay) connectChild(ctx context.Context) (net.Conn, error) {
	deadline, cancel := context.WithTimeout(ctx, peerHandshake)
	defer cancel()
	for {
		c, err := loopDial(deadline, r.target)
		if err == nil {
			return c, nil
		}
		select {
		case <-deadline.Done():
			return nil, err
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func linkProtocolError(err error) bool {
	return errors.Is(err, errLinkAuth) || errors.Is(err, errLinkMode) ||
		errors.Is(err, errLinkTag) || errors.Is(err, errLinkSize) || errors.Is(err, errLinkCut)
}

func mismatch(err error) bool { return linkProtocolError(err) || isTimeout(err) }

func (a *App) runRelay(ctx context.Context, r audioRelay) {
	defer a.wg.Done()
	defer r.listener.Close()
	stop := context.AfterFunc(ctx, func() { r.listener.Close() })
	defer stop()
	channel := r.label()
	logf("event=relay_listening role=%s address=%s encrypted=%t", channel, r.listener.Addr(), r.policy.encrypted)
	mark := func(ready bool) {
		a.mu.Lock()
		a.streaming[r.role] = ready
		if ready {
			delete(a.networkIssues, channel)
		}
		a.mu.Unlock()
	}
	for generation := 1; ctx.Err() == nil; generation++ {
		c, err := r.listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				a.setNetworkIssue(channel, fmt.Sprintf("Could not accept %s connections: %v", r.channel(), err))
			}
			return
		}
		s, hs := r.connect(ctx, c, mark)
		c.Close()
		if ctx.Err() == nil && r.policy.encrypted && (mismatch(hs) || s.side == "peer" && linkProtocolError(s.err)) {
			a.setNetworkIssue(channel, linkMismatch)
		} else if errors.Is(s.err, errLinkWrap) {
			a.setNetworkIssue(channel, "Encrypted connection reached its frame limit.")
		}
		logf("event=relay_close role=%s generation=%d encrypted=%t bytes=%d frames=%d max_write_us=%d sndbuf_bytes=%d reason=%q",
			channel, generation, r.policy.encrypted, s.bytes, s.frames, s.maxWrite.Microseconds(), s.sendBuffer, s.reason())
	}
}

func isTimeout(err error) bool {
	var e net.Error
	return errors.As(err, &e) && e.Timeout()
}

func (a *App) setNetworkIssue(channel, note string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.networkIssues == nil {
		a.networkIssues = make(map[string]string)
	}
	if note == "" {
		delete(a.networkIssues, channel)
	} else {
		a.networkIssues[channel] = note
	}
}
