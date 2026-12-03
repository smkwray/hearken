package main

import (
	"bufio"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const (
	linkVersion = 1
	helloSize   = 4 + 1 + 32
	frameMax    = 4096
)

var (
	errLinkMode = errors.New("mode mismatch")
	errLinkAuth = errors.New("auth failure")
	errLinkTag  = errors.New("tag failure")
	errLinkSize = errors.New("bad frame length")
	errLinkCut  = errors.New("truncated frame")
	errLinkWrap = errors.New("frame counter exhausted")
)

// sealedConn authenticates a complete frame before returning any of its bytes.
// One reader and one writer may operate concurrently, with independent state.
type sealedConn struct {
	net.Conn
	rx, tx  linkCipher
	reader  *bufio.Reader
	size    [2]byte
	rbuf    [frameMax + chacha20poly1305.Overhead]byte
	wbuf    [2 + frameMax + chacha20poly1305.Overhead]byte
	pending []byte
}

type linkCipher struct {
	aead  cipher.AEAD
	seq   uint64
	nonce [chacha20poly1305.NonceSize]byte
}

func (s *linkCipher) nextNonce() ([]byte, error) {
	if s.seq == math.MaxUint64 {
		return nil, errLinkWrap
	}
	binary.BigEndian.PutUint64(s.nonce[4:], s.seq)
	s.seq++
	return s.nonce[:], nil
}

func (c *sealedConn) readFrame() ([]byte, error) {
	if n, err := io.ReadFull(c.reader, c.size[:]); err != nil {
		if n != 0 {
			return nil, fmt.Errorf("%w: %w", errLinkCut, err)
		}
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(c.size[:]))
	if n <= chacha20poly1305.Overhead || n > len(c.rbuf) {
		return nil, errLinkSize
	}
	if _, err := io.ReadFull(c.reader, c.rbuf[:n]); err != nil {
		return nil, fmt.Errorf("%w: %w", errLinkCut, err)
	}
	nonce, err := c.rx.nextNonce()
	if err != nil {
		return nil, err
	}
	b, err := c.rx.aead.Open(c.rbuf[:0], nonce, c.rbuf[:n], c.size[:])
	if err != nil {
		return nil, errLinkTag
	}
	return b, nil
}

func (c *sealedConn) writeFrame(p []byte) error {
	nonce, err := c.tx.nextNonce()
	if err != nil {
		return err
	}
	b := c.wbuf[:2]
	binary.BigEndian.PutUint16(b, uint16(len(p)+chacha20poly1305.Overhead))
	wire := c.tx.aead.Seal(b, nonce, p, b)
	return writeLink(c.Conn, wire)
}

func (c *sealedConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.pending) == 0 {
		var err error
		c.pending, err = c.readFrame()
		if err != nil {
			c.Close()
			return 0, err
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *sealedConn) Write(p []byte) (int, error) {
	var sent int
	for len(p) > 0 {
		n := min(len(p), frameMax)
		if err := c.writeFrame(p[:n]); err != nil {
			c.Close()
			return sent, err
		}
		sent += n
		p = p[n:]
	}
	return sent, nil
}

func writeLink(c net.Conn, payload []byte) error {
	n, err := c.Write(payload)
	if err == nil && n != len(payload) {
		return io.ErrShortWrite
	}
	return err
}

func exchangeHello(c net.Conn, first bool, channel string) (local, remote [helloSize]byte, err error) {
	copy(local[:], "HKN1")
	local[4] = linkVersion
	for {
		if _, err = rand.Read(local[5:]); err != nil {
			return
		}
		// A previous plain control server uses line commands. Keep the entire
		// initial hello newline-free even when it reaches that parser.
		if channel != "control" || !hasNewline(local[5:]) {
			break
		}
	}
	if first {
		if err = writeLink(c, local[:]); err != nil {
			return
		}
	}
	if _, err = io.ReadFull(c, remote[:5]); err != nil {
		return
	}
	if string(remote[:4]) != "HKN1" || remote[4] != linkVersion {
		err = errLinkMode
		return
	}
	if _, err = io.ReadFull(c, remote[5:]); err == nil && !first {
		err = writeLink(c, local[:])
	}
	return
}

func hasNewline(b []byte) bool {
	for _, v := range b {
		if v == '\n' {
			return true
		}
	}
	return false
}

func confirmLink(c net.Conn, key [32]byte, first bool, channel string, timeout time.Duration) (*sealedConn, error) {
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	local, remote, err := exchangeHello(c, first, channel)
	if err != nil {
		if (first || remote[0] != 0) && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, errLinkMode
		}
		return nil, err
	}
	firstHello, secondHello := local[:], remote[:]
	if !first {
		firstHello, secondHello = secondHello, firstHello
	}
	var salt [64]byte
	copy(salt[:32], firstHello[5:])
	copy(salt[32:], secondHello[5:])
	h := sha256.New()
	h.Write(firstHello)
	h.Write(secondHello)
	transcript := h.Sum(nil)

	makeCipher := func(label string) (linkCipher, error) {
		var k [chacha20poly1305.KeySize]byte
		if _, err := io.ReadFull(hkdf.New(sha256.New, key[:], salt[:], []byte("hearken v1 "+channel+" "+label)), k[:]); err != nil {
			return linkCipher{}, err
		}
		aead, err := chacha20poly1305.New(k[:])
		return linkCipher{aead: aead}, err
	}
	fwd, err := makeCipher("first-to-second")
	if err != nil {
		return nil, err
	}
	rev, err := makeCipher("second-to-first")
	if err != nil {
		return nil, err
	}
	s := &sealedConn{Conn: c, rx: rev, tx: fwd}
	// Pull the length and body together when TCP already has a complete frame.
	s.reader = bufio.NewReaderSize(c, len(s.rbuf)+len(s.size))
	if !first {
		s.rx, s.tx = s.tx, s.rx
	}
	if first {
		if err := s.writeFrame(transcript); err != nil {
			return nil, err
		}
	}
	proof, err := s.readFrame()
	if err != nil {
		if errors.Is(err, errLinkTag) || errors.Is(err, io.EOF) {
			return nil, errLinkAuth
		}
		return nil, err
	}
	if subtle.ConstantTimeCompare(proof, transcript) != 1 {
		return nil, errLinkAuth
	}
	if !first {
		if err := s.writeFrame(transcript); err != nil {
			return nil, err
		}
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return s, nil
}
