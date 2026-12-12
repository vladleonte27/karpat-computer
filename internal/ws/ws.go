package ws

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Conn is a minimal, zero-dependency RFC 6455 WebSocket connection (client or server).
type Conn struct {
	raw    net.Conn
	br     *bufio.Reader
	server bool // server frames MUST NOT be masked; client frames MUST be masked
	wmu    sync.Mutex
	rmu    sync.Mutex
}

// Accept upgrades an incoming HTTP request to an RFC 6455 WebSocket connection (for /vnc RFB proxy).
func Accept(w http.ResponseWriter, r *http.Request, preferredSubprotocol string) (*Conn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return nil, errors.New("missing Upgrade: websocket header")
	}
	secKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if secKey == "" {
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("response writer does not support hijacking")
	}
	raw, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(secKey + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	var sb strings.Builder
	sb.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&sb, "Sec-WebSocket-Accept: %s\r\n", accept)
	if preferredSubprotocol != "" && strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), preferredSubprotocol) {
		fmt.Fprintf(&sb, "Sec-WebSocket-Protocol: %s\r\n", preferredSubprotocol)
	}
	sb.WriteString("\r\n")
	if _, err := io.WriteString(raw, sb.String()); err != nil {
		_ = raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return &Conn{raw: raw, br: rw.Reader, server: true}, nil
}

// Dial connects to an unencrypted ws:// endpoint (e.g. local Chromium CDP on 127.0.0.1).
func Dial(rawURL string, timeout time.Duration) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported ws scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	conn, err := net.DialTimeout("tcp", host, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	req := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, secKey,
	)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: HTTP %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(secKey + wsGUID))
	expected := base64.StdEncoding.EncodeToString(sum[:])
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != expected {
		_ = conn.Close()
		return nil, errors.New("websocket handshake: invalid Sec-WebSocket-Accept")
	}

	_ = conn.SetDeadline(time.Time{})
	return &Conn{raw: conn, br: br}, nil
}

// WriteText sends an RFC 6455 text frame.
func (c *Conn) WriteText(payload []byte) error {
	return c.writeFrame(0x1, payload)
}

// WriteBinary sends an RFC 6455 binary frame (used by /vnc RFB proxy).
func (c *Conn) WriteBinary(payload []byte) error {
	return c.writeFrame(0x2, payload)
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0f) // FIN=1
	n := len(payload)
	idx := 2
	maskBit := byte(0x80)
	if c.server {
		maskBit = 0
	}
	switch {
	case n < 126:
		header[1] = maskBit | byte(n)
	case n <= 65535:
		header[1] = maskBit | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		idx = 4
	default:
		header[1] = maskBit | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		idx = 10
	}

	if c.server {
		if _, err := c.raw.Write(header[:idx]); err != nil {
			return err
		}
		if n > 0 {
			if _, err := c.raw.Write(payload); err != nil {
				return err
			}
		}
		return nil
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(header[idx:idx+4], mask[:])
	idx += 4

	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i&3]
	}

	if _, err := c.raw.Write(header[:idx]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.raw.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

// ReadMessage reads a complete (possibly fragmented) text/binary message, replying to pings automatically.
func (c *Conn) ReadMessage() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	var assembled []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		opcode := hdr[0] & 0x0f
		masked := (hdr[1] & 0x80) != 0
		length := uint64(hdr[1] & 0x7f)

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}

		// Guard against runaway frame allocation (64 MB max for huge CDP screenshots).
		if length > 64*1024*1024 {
			return nil, fmt.Errorf("websocket frame too large: %d", length)
		}

		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
				return nil, err
			}
		}

		payload := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= maskKey[i&3]
				}
			}
		}

		switch opcode {
		case 0x8: // Close
			_ = c.writeFrame(0x8, nil)
			return nil, io.EOF
		case 0x9: // Ping -> Pong
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // Pong
			continue
		case 0x0, 0x1, 0x2:
			assembled = append(assembled, payload...)
			if fin {
				return assembled, nil
			}
		}
	}
}

func (c *Conn) Close() error {
	return c.raw.Close()
}
