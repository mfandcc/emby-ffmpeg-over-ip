package protocol

import (
	"errors"
	"io"
	"os"
)

// DefaultFileChunkSize is the chunk size used when streaming files over the framed connection.
const DefaultFileChunkSize = 256 * 1024

// StreamFile streams localPath over c using msgType (MsgInputFile or MsgFileChunk),
// carrying logicalPath in each FileChunk header. Handles 0-byte, small, exact-multiple,
// and multi-chunk files identically.
func StreamFile(c *Conn, msgType byte, logicalPath string, localPath string, chunkSize int) (uint64, error) {
	if chunkSize <= 0 {
		chunkSize = DefaultFileChunkSize
	}
	f, err := os.Open(localPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	buf := make([]byte, chunkSize)
	var offset uint64
	first := true

	for {
		n, rerr := f.Read(buf)
		isEOF := errors.Is(rerr, io.EOF)
		if rerr != nil && !isEOF {
			return offset, rerr
		}
		if n > 0 || (first && isEOF) {
			var flags byte
			if first {
				flags |= FileFlagStart
				first = false
			}
			if isEOF {
				flags |= FileFlagFinal
			}
			payload, err := EncodeFileChunk(logicalPath, offset, flags, buf[:n])
			if err != nil {
				return offset, err
			}
			if err := c.WriteFrame(msgType, payload); err != nil {
				return offset, err
			}
			offset += uint64(n)
		}
		if isEOF {
			if n == 0 && offset > 0 {
				payload, err := EncodeFileChunk(logicalPath, offset, FileFlagFinal, nil)
				if err != nil {
					return offset, err
				}
				if err := c.WriteFrame(msgType, payload); err != nil {
					return offset, err
				}
			}
			return offset, nil
		}
	}
}
