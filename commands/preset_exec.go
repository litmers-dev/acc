package commands

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var errExec = errors.New("preset sandbox exec unavailable or incomplete")

type presetExitError struct {
	code int
}

func (e *presetExitError) Error() string {
	return fmt.Sprintf("preset process exited with code %d", e.code)
}

// The standalone CLI builds offline with the standard library. Speak only
// the uncompressed RFC 6455 subset used by /v1/sandboxes/{id}/exec.
func (c *Client) presetExec(org, sandbox string, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command, _ := json.Marshal(append([]string{"acc-preset"}, args...))
	req, err := http.NewRequestWithContext(ctx, "GET", c.Base+"/v1/sandboxes/"+sandbox+"/exec?command="+url.QueryEscape(string(command)), nil)
	if err != nil {
		return nil, errExec
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("X-ACC-Org", org)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", key)
	// A fresh HTTP/1 connection avoids HTTP/2 upgrades and automatic
	// retries of a mutating exec GET on a reused connection.
	client := *c.HTTP
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if base, ok := transport.(*http.Transport); ok {
		tr := base.Clone()
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP1(true)
		client.Transport = tr
		defer tr.CloseIdleConnections()
	}
	client.Timeout = 0 // A Client timeout wraps the upgraded body in a read-only closer.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errExec
	}
	defer resp.Body.Close()
	if resp.StatusCode != 101 {
		return nil, fmt.Errorf("preset sandbox exec unavailable (HTTP %d)", resp.StatusCode)
	}
	accept := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || !strings.EqualFold(resp.Header.Get("Connection"), "upgrade") ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(accept[:]) ||
		resp.Header.Get("Sec-WebSocket-Extensions") != "" || resp.Header.Get("Sec-WebSocket-Protocol") != "" {
		return nil, errExec
	}
	if writeShortFrame(conn, 1, []byte(`{"type":"eof"}`)) != nil {
		return nil, errExec
	}
	data, err := presetStreamContext(ctx, conn)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return data, err
}

func writeShortFrame(w io.Writer, opcode byte, data []byte) error {
	var mask [4]byte
	rand.Read(mask[:])
	frame := append([]byte{128 | opcode, 128 | byte(len(data))}, mask[:]...)
	for i, b := range data {
		frame = append(frame, b^mask[i%4])
	}
	_, err := w.Write(frame)
	return err
}

// Only stdout (channel 1) followed by an explicit successful exit is usable.
// Never forward remote stderr, protocol errors or partial output.
func presetStream(conn io.ReadWriter) ([]byte, error) {
	return presetStreamContext(context.Background(), conn)
}

// presetStreamContext closes an upgraded connection when its context ends.
// Closing the connection is necessary because a blocked ReadFull has no
// context-aware form. The stream's caller can then distinguish cancellation
// from a malformed or incomplete remote response.
func presetStreamContext(ctx context.Context, conn io.ReadWriter) (result []byte, resultErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	stop := context.AfterFunc(ctx, func() {
		if closer, ok := conn.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	defer stop()
	defer func() {
		if resultErr != nil && ctx.Err() != nil {
			result = nil
			resultErr = ctx.Err()
		}
	}()

	var stdout bytes.Buffer
	var msg []byte
	var kind byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(conn, h[:]); err != nil || h[0]&0x70 != 0 || h[1]&128 != 0 {
			return nil, errExec
		}
		final, op := h[0]&128 != 0, h[0]&15
		n := uint64(h[1])
		switch n {
		case 126:
			var size uint16
			if binary.Read(conn, binary.BigEndian, &size) != nil || size < 126 {
				return nil, errExec
			}
			n = uint64(size)
		case 127:
			if binary.Read(conn, binary.BigEndian, &n) != nil || n < 65536 {
				return nil, errExec
			}
		}
		if op >= 8 {
			if !final || n > 125 || op != 9 && op != 10 {
				return nil, errExec
			}
			payload := make([]byte, n)
			if _, err := io.ReadFull(conn, payload); err != nil || op == 9 && writeShortFrame(conn, 10, payload) != nil {
				return nil, errExec
			}
			continue
		}
		// Continuations are legal only inside a fragmented message.
		if op > 2 || (op == 0) != (kind != 0) || n > uint64((32<<20)+1-len(msg)) {
			return nil, errExec
		}
		if op != 0 {
			kind = op
		}
		start := len(msg)
		msg = append(msg, make([]byte, n)...)
		if _, err := io.ReadFull(conn, msg[start:]); err != nil {
			return nil, errExec
		}
		if !final {
			continue
		}
		if kind == 1 {
			var exit struct {
				Type     string
				ExitCode *int
			}
			if json.Unmarshal(msg, &exit) != nil || exit.Type != "exit" || exit.ExitCode == nil {
				return nil, errExec
			}
			if *exit.ExitCode != 0 {
				return nil, &presetExitError{code: *exit.ExitCode}
			}
			return stdout.Bytes(), nil
		}
		if len(msg) == 0 || msg[0] != 1 && msg[0] != 2 {
			return nil, errExec
		}
		if msg[0] == 1 {
			if stdout.Len()+len(msg)-1 > 32<<20 {
				return nil, errExec
			}
			stdout.Write(msg[1:])
		}
		msg = msg[:0]
		kind = 0
	}
}
