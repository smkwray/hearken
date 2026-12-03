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
	if err := c.Control(func(fd uintptr) {
		optErr = setLoopBuffers(fd)
		if optErr == nil {
			var size int
			size, optErr = effectiveReceiveBuffer(fd)
			if optErr == nil && (size <= 0 || size > 2*loopBuffer) {
				optErr = fmt.Errorf("unexpected loopback receive buffer: %d bytes", size)
			}
		}
	}); err != nil {
		return err
	}
	return optErr
}

func loopListen(ctx context.Context, port int) (net.Listener, error) {
	lc := net.ListenConfig{Control: loopOptions}
	return lc.Listen(ctx, "tcp4", address(loopIP, port))
}

func loopDial(ctx context.Context, network, target string) (net.Conn, error) {
	d := net.Dialer{Timeout: peerHandshake, Control: loopOptions}
	c, err := d.DialContext(ctx, network, target)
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
	rc, err := c.(syscall.Conn).SyscallConn()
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
	policy      linkPolicy
	listener    net.Listener
	target      string
	localSocket string // Darwin playback uses a private Unix socket
	sendKB      int
	readLimit   time.Duration
}

type audioPath struct {
	role
	ip       string
	sourceIP string
	port     int
	relay    *audioRelay
}

// planAudio selects both the child endpoint and who owns the network socket.
func planAudio(r role, p linkPolicy, c Config) audioPath {
	path := audioPath{role: r, ip: c.PeerIP, port: r.publicPort()}
	if r.host() {
		path.ip = p.bind
	} else if tailscaleAddress(p.bind) {
		path.sourceIP = p.bind
	}
	if p.encrypted {
		path.ip, path.port = loopIP, r.childPort()
		path.relay = &audioRelay{
			role: r, policy: p, sendKB: c.SndBufKB,
			readLimit: time.Duration(peerTimeoutUs(c)) * time.Microsecond,
			target:    address(c.PeerIP, r.publicPort()),
		}
		if r.host() {
			path.relay.target = address(path.ip, path.port)
		}
	}
	return path
}

func (r *audioRelay) listen(ctx context.Context, childPort int) error {
	var err error
	if r.host() {
		r.listener, err = r.policy.listen(ctx, r.publicPort())
	} else if r.localSocket != "" {
		lc := net.ListenConfig{Control: loopOptions}
		r.listener, err = lc.Listen(ctx, "unix", r.localSocket)
	} else {
		r.listener, err = loopListen(ctx, childPort)
	}
	return err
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
func relayAudio(ctx context.Context, child net.Conn, peer *sealedConn, fromCapture bool, readLimit time.Duration) relayStats {
	source, dest := child, net.Conn(peer)
	sourceSide, destSide := "child", "peer"
	if !fromCapture {
		source, dest = peer, child
		sourceSide, destSide = destSide, sourceSide
	}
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
	var ack = [1]byte{1}
	for {
		var payload []byte
		var err error
		if fromCapture {
			payload, err = readCaptureBlock(child, buf[:])
		} else {
			peer.SetReadDeadline(time.Now().Add(readLimit))
			payload, err = peer.readFrame()
		}
		if err != nil {
			s.err = err
			break
		}
		before := time.Now()
		dest.SetWriteDeadline(before.Add(peerWriteTimeout))
		var writeErr error
		if fromCapture {
			writeErr = peer.writeFrame(payload)
		} else {
			writeErr = writeLink(child, payload)
		}
		s.maxWrite = max(s.maxWrite, time.Since(before))
		if writeErr != nil {
			s.side, s.err = destSide, writeErr
			break
		}
		s.bytes += int64(len(payload))
		s.frames++
		if fromCapture {
			// One byte cannot fill the loopback queue: the capture worker must
			// read this acknowledgement before submitting another block.
			if err := writeLink(child, ack[:]); err != nil {
				s.err = err
				break
			}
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
	pc, err := confirmLink(peer, r.policy.key, r.plays(), r.channel(), peerHandshake)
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
	return relayAudio(ctx, child, pc, !r.plays(), r.readLimit), nil
}

// The relay may be ready a little before its player or capture helper has opened
// the local socket. Wait only for that startup window; never buffer audio in Go.
func (r audioRelay) connectChild(ctx context.Context) (net.Conn, error) {
	deadline, cancel := context.WithTimeout(ctx, peerHandshake)
	defer cancel()
	network, target := "tcp4", r.target
	if r.localSocket != "" {
		network, target = "unix", r.localSocket
	}
	for {
		c, err := loopDial(deadline, network, target)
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
		if ctx.Err() == nil && (mismatch(hs) || s.side == "peer" && linkProtocolError(s.err)) {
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
