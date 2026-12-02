package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
)

const (
	ProtoVersion byte = 0x01

	MsgNonce     byte = 0x01 // server -> client: 32-byte random nonce
	MsgExec      byte = 0x02 // client -> server: JSON ExecRequest
	MsgAuthOK    byte = 0x03 // server -> client: 32-byte server HMAC proof
	MsgError     byte = 0x04 // either -> either: UTF-8 error text
	MsgInputFile byte = 0x05 // client -> server: FileChunk (pre-exec small local input files)
	MsgInputDone byte = 0x06 // client -> server: empty, signals all input files sent
	MsgStdin     byte = 0x10 // client -> server: raw stdin bytes
	MsgStdinEOF  byte = 0x11 // client -> server: empty
	MsgStdout    byte = 0x20 // server -> client: raw stdout bytes
	MsgStderr    byte = 0x21 // server -> client: raw stderr bytes
	MsgFileChunk byte = 0x30 // server -> client: FileChunk binary payload
	MsgExit      byte = 0x40 // server -> client: 4-byte int32 exit code (big-endian)
	MsgExitAck   byte = 0x41 // client -> server: empty, confirms client finished writing files & received exit

	MaxFrameSize = 32 * 1024 * 1024 // 32 MiB safety cap per frame

	FileFlagStart byte = 0x01
	FileFlagFinal byte = 0x02
)

// ExecRequest is sent by the client during the handshake after receiving MsgNonce.
type ExecRequest struct {
	Version byte     `json:"version"`
	Tool    string   `json:"tool"`
	Args    []string `json:"args"`
	MAC     string   `json:"mac"`
}

// Conn wraps an io.ReadWriteCloser with serialized, length-prefixed framed I/O.
type Conn struct {
	rwc io.ReadWriteCloser
	wmu sync.Mutex
}

func NewConn(rwc io.ReadWriteCloser) *Conn {
	return &Conn{rwc: rwc}
}

func (c *Conn) Close() error {
	return c.rwc.Close()
}

// WriteFrame writes a 5-byte header [1B type][4B big-endian len] followed by payload.
// Uses writev (net.Buffers) when possible to coalesce header and payload into a single syscall.
func (c *Conn) WriteFrame(msgType byte, payload []byte) error {
	if len(payload) > MaxFrameSize {
		return fmt.Errorf("frame too large: %d", len(payload))
	}
	var hdr [5]byte
	hdr[0] = msgType
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))

	c.wmu.Lock()
	defer c.wmu.Unlock()

	if len(payload) == 0 {
		_, err := c.rwc.Write(hdr[:])
		return err
	}
	// Coalesce small frames on the stack to avoid two TCP packets under TCP_NODELAY.
	if len(payload) <= 4096 {
		var stack [5 + 4096]byte
		copy(stack[:5], hdr[:])
		copy(stack[5:], payload)
		_, err := c.rwc.Write(stack[:5+len(payload)])
		return err
	}
	bufs := net.Buffers{hdr[:], payload}
	_, err := bufs.WriteTo(c.rwc)
	return err
}

// ReadFrame reads one length-prefixed frame.
func (c *Conn) ReadFrame() (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(c.rwc, hdr[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > MaxFrameSize {
		return 0, nil, fmt.Errorf("incoming frame exceeds limit: %d", length)
	}
	if length == 0 {
		return hdr[0], nil, nil
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(c.rwc, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}

// ComputeClientMAC authenticates the nonce, requested tool name, and full argument vector.
func ComputeClientMAC(secret string, nonce []byte, tool string, args []string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte("foip-client-v1:"))
	h.Write(nonce)
	h.Write([]byte{0})
	h.Write([]byte(tool))
	for _, a := range args {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func VerifyClientMAC(secret string, nonce []byte, tool string, args []string, gotHex string) bool {
	expected := ComputeClientMAC(secret, nonce, tool, args)
	return hmac.Equal([]byte(expected), []byte(strings.ToLower(gotHex)))
}

// ComputeServerMAC proves to the client that the server possesses authSecret for this nonce.
func ComputeServerMAC(secret string, nonce []byte) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte("foip-server-v1:"))
	h.Write(nonce)
	return h.Sum(nil)
}

func VerifyServerMAC(secret string, nonce, got []byte) bool {
	expected := ComputeServerMAC(secret, nonce)
	return hmac.Equal(expected, got)
}

// EncodeFileChunk packs: [2B pathLen][path][8B offset][1B flags][data].
func EncodeFileChunk(relPath string, offset uint64, flags byte, data []byte) ([]byte, error) {
	pb := []byte(relPath)
	if len(pb) == 0 || len(pb) > 65535 {
		return nil, errors.New("invalid file path length")
	}
	if 2+len(pb)+8+1+len(data) > MaxFrameSize {
		return nil, errors.New("file chunk exceeds max frame size")
	}
	out := make([]byte, 2+len(pb)+8+1+len(data))
	binary.BigEndian.PutUint16(out[0:2], uint16(len(pb)))
	copy(out[2:2+len(pb)], pb)
	binary.BigEndian.PutUint64(out[2+len(pb):10+len(pb)], offset)
	out[10+len(pb)] = flags
	copy(out[11+len(pb):], data)
	return out, nil
}

// DecodeFileChunk unpacks a FileChunk payload produced by EncodeFileChunk.
func DecodeFileChunk(payload []byte) (relPath string, offset uint64, flags byte, data []byte, err error) {
	if len(payload) < 11 {
		return "", 0, 0, nil, errors.New("file chunk too short")
	}
	pLen := int(binary.BigEndian.Uint16(payload[0:2]))
	if pLen == 0 || len(payload) < 2+pLen+9 {
		return "", 0, 0, nil, errors.New("corrupt file chunk header")
	}
	relPath = string(payload[2 : 2+pLen])
	offset = binary.BigEndian.Uint64(payload[2+pLen : 10+pLen])
	flags = payload[10+pLen]
	data = payload[11+pLen:]
	return relPath, offset, flags, data, nil
}

// StripJSONC strips UTF-8 BOM, // and /* */ comments, and trailing commas while preserving string literals.
func StripJSONC(input []byte) []byte {
	// Strip UTF-8 BOM if present.
	if len(input) >= 3 && input[0] == 0xEF && input[1] == 0xBB && input[2] == 0xBF {
		input = input[3:]
	}
	out := make([]byte, 0, len(input))
	inString := false
	escaped := false
	n := len(input)
	for i := 0; i < n; i++ {
		c := input[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < n && input[i+1] == '/' {
			i += 2
			for i < n && input[i] != '\n' {
				i++
			}
			if i < n {
				out = append(out, '\n')
			}
			continue
		}
		if c == '/' && i+1 < n && input[i+1] == '*' {
			i += 2
			for i+1 < n && !(input[i] == '*' && input[i+1] == '/') {
				if input[i] == '\n' {
					out = append(out, '\n')
				}
				i++
			}
			i++
			continue
		}
		out = append(out, c)
	}
	return stripTrailingCommas(out)
}

func stripTrailingCommas(in []byte) []byte {
	out := make([]byte, 0, len(in))
	inString := false
	escaped := false
	n := len(in)
	for i := 0; i < n; i++ {
		c := in[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < n && (in[j] == ' ' || in[j] == '\t' || in[j] == '\r' || in[j] == '\n') {
				j++
			}
			if j < n && (in[j] == '}' || in[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func UnmarshalJSONC(raw []byte, dst any) error {
	clean := StripJSONC(raw)
	return json.Unmarshal(clean, dst)
}

var urlSchemes = []string{"https://", "http://", "rtsp://", "rtmp://", "ftps://", "ftp://", "sftp://"}

// SanitizeArgForLog redacts embedded credentials, paths, and query parameters in URLs for safe logging.
func SanitizeArgForLog(arg string) string {
	for _, scheme := range urlSchemes {
		idx := strings.Index(arg, scheme)
		if idx < 0 {
			continue
		}
		prefix := arg[:idx+len(scheme)]
		rest := arg[idx+len(scheme):]

		authority := rest
		hasPathOrQuery := false
		if sep := strings.IndexAny(rest, "/?"); sep >= 0 {
			authority = rest[:sep]
			hasPathOrQuery = true
		}
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			authority = "[REDACTED]@" + authority[at+1:]
		}
		if hasPathOrQuery {
			return prefix + authority + "/[REDACTED]"
		}
		return prefix + authority
	}
	return arg
}

// DefaultSyncPrefixes are the standard Emby container paths mapped between client and server.
var DefaultSyncPrefixes = []string{
	"/config/cache/",
	"/config/transcoding-temp/",
	"/config/metadata/",
	"/config/data/",
	"/tmp/",
}
