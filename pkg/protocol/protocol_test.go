package protocol

import (
	"bytes"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStripJSONCAndUnmarshal(t *testing.T) {
	// Include UTF-8 BOM, line comments, block comments, URLs inside strings, escaped quotes, trailing commas.
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
		// Line comment
		"log": "stdout",
		"address": "0.0.0.0:5050",
		/* Multi-line
		   block comment */
		"rewrites": [
			["http://172.17.0.2:3000", "http://192.168.1.10:3000"], // trailing comma + inline comment
		],
		"escaped": "quote \" // not a comment /* also not */",
	}`)...)

	var dst struct {
		Log      string     `json:"log"`
		Address  string     `json:"address"`
		Rewrites [][]string `json:"rewrites"`
		Escaped  string     `json:"escaped"`
	}
	if err := UnmarshalJSONC(raw, &dst); err != nil {
		t.Fatalf("UnmarshalJSONC failed: %v\ncleaned:\n%s", err, string(StripJSONC(raw)))
	}
	if dst.Address != "0.0.0.0:5050" {
		t.Fatalf("unexpected address: %q", dst.Address)
	}
	if len(dst.Rewrites) != 1 || dst.Rewrites[0][0] != "http://172.17.0.2:3000" || dst.Rewrites[0][1] != "http://192.168.1.10:3000" {
		t.Fatalf("unexpected rewrites: %#v", dst.Rewrites)
	}
	wantEsc := `quote " // not a comment /* also not */`
	if dst.Escaped != wantEsc {
		t.Fatalf("unexpected escaped string: got %q want %q", dst.Escaped, wantEsc)
	}

	// Ensure unterminated block comment does not panic.
	_ = StripJSONC([]byte(`{"a":1} /* unterminated`))
}

func TestHMACVerification(t *testing.T) {
	nonce := bytes.Repeat([]byte{0xab}, 32)
	secret := "test-secret-value"
	args := []string{"-hide_banner", "-version"}

	mac := ComputeClientMAC(secret, nonce, "ffmpeg", args)
	if !VerifyClientMAC(secret, nonce, "ffmpeg", args, mac) {
		t.Fatal("valid client MAC rejected")
	}
	if !VerifyClientMAC(secret, nonce, "ffmpeg", args, string(bytes.ToUpper([]byte(mac)))) {
		t.Fatal("uppercase client MAC rejected")
	}
	if VerifyClientMAC("wrong", nonce, "ffmpeg", args, mac) {
		t.Fatal("wrong secret accepted")
	}
	if VerifyClientMAC(secret, nonce, "ffprobe", args, mac) {
		t.Fatal("tampered tool accepted")
	}
	if VerifyClientMAC(secret, nonce, "ffmpeg", []string{"-version"}, mac) {
		t.Fatal("tampered args accepted")
	}

	srv := ComputeServerMAC(secret, nonce)
	if !VerifyServerMAC(secret, nonce, srv) {
		t.Fatal("valid server MAC rejected")
	}
	if VerifyServerMAC("wrong", nonce, srv) {
		t.Fatal("wrong server secret accepted")
	}
	if VerifyServerMAC(secret, bytes.Repeat([]byte{0xcd}, 32), srv) {
		t.Fatal("wrong nonce accepted")
	}
}

func TestFileChunkRoundTrip(t *testing.T) {
	data := []byte("hello-chromaprint-bytes")
	enc, err := EncodeFileChunk("/config/cache/temp/fp1", 4096, FileFlagStart|FileFlagFinal, data)
	if err != nil {
		t.Fatalf("EncodeFileChunk: %v", err)
	}
	path, off, flags, got, err := DecodeFileChunk(enc)
	if err != nil {
		t.Fatalf("DecodeFileChunk: %v", err)
	}
	if path != "/config/cache/temp/fp1" || off != 4096 || flags != (FileFlagStart|FileFlagFinal) || !bytes.Equal(got, data) {
		t.Fatalf("mismatch: path=%q off=%d flags=%d data=%q", path, off, flags, got)
	}

	if _, err := EncodeFileChunk("", 0, FileFlagStart, nil); err == nil {
		t.Fatal("expected error for empty path")
	}
	if _, _, _, _, err := DecodeFileChunk([]byte{0, 1}); err == nil {
		t.Fatal("expected error for truncated payload")
	}
}

func TestSanitizeArgForLog(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://192.168.1.10:3000/api/redirect?token=secret123", "http://192.168.1.10:3000/[REDACTED]"},
		{"https://user:pass@media.example.com:8443/private/video.mkv?sign=xyz", "https://[REDACTED]@media.example.com:8443/[REDACTED]"},
		{"rtsp://admin:123456@192.168.1.50:554/stream1", "rtsp://[REDACTED]@192.168.1.50:554/[REDACTED]"},
		{"http://192.168.1.10:3000", "http://192.168.1.10:3000"},
		{"-hide_banner", "-hide_banner"},
	}
	for _, tc := range cases {
		if got := SanitizeArgForLog(tc.in); got != tc.want {
			t.Errorf("SanitizeArgForLog(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFrameRoundTripAndConcurrency(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	ca := NewConn(a)
	cb := NewConn(b)

	small := []byte("hello-small")
	large := make([]byte, 64*1024)
	_, _ = rand.Read(large)

	errCh := make(chan error, 1)
	go func() {
		if err := ca.WriteFrame(MsgStdinEOF, nil); err != nil {
			errCh <- err
			return
		}
		if err := ca.WriteFrame(MsgStdout, small); err != nil {
			errCh <- err
			return
		}
		if err := ca.WriteFrame(MsgStderr, large); err != nil {
			errCh <- err
			return
		}
		// Concurrent writes from two goroutines must not interleave frames.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_ = ca.WriteFrame(MsgStdout, []byte("A"))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_ = ca.WriteFrame(MsgStderr, []byte("B"))
			}
		}()
		wg.Wait()
		errCh <- nil
	}()

	mt, pl, err := cb.ReadFrame()
	if err != nil || mt != MsgStdinEOF || len(pl) != 0 {
		t.Fatalf("empty frame mismatch: mt=0x%02x len=%d err=%v", mt, len(pl), err)
	}
	mt, pl, err = cb.ReadFrame()
	if err != nil || mt != MsgStdout || !bytes.Equal(pl, small) {
		t.Fatalf("small frame mismatch: mt=0x%02x pl=%q err=%v", mt, pl, err)
	}
	mt, pl, err = cb.ReadFrame()
	if err != nil || mt != MsgStderr || !bytes.Equal(pl, large) {
		t.Fatalf("large frame mismatch: mt=0x%02x len=%d err=%v", mt, len(pl), err)
	}
	countA, countB := 0, 0
	for i := 0; i < 40; i++ {
		mt, pl, err := cb.ReadFrame()
		if err != nil {
			t.Fatalf("concurrent read %d: %v", i, err)
		}
		if mt == MsgStdout && string(pl) == "A" {
			countA++
		} else if mt == MsgStderr && string(pl) == "B" {
			countB++
		} else {
			t.Fatalf("unexpected concurrent frame: mt=0x%02x pl=%q", mt, pl)
		}
	}
	if countA != 20 || countB != 20 {
		t.Fatalf("concurrent counts mismatch: A=%d B=%d", countA, countB)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("writer error: %v", err)
	}
}

func TestStreamFileSizes(t *testing.T) {
	dir := t.TempDir()
	const chunkSize = 4096
	sizes := []int{0, 17, chunkSize, chunkSize*2 + 123}

	for _, sz := range sizes {
		want := make([]byte, sz)
		_, _ = rand.Read(want)
		local := filepath.Join(dir, "sample.bin")
		if err := os.WriteFile(local, want, 0644); err != nil {
			t.Fatalf("write sample: %v", err)
		}

		a, b := net.Pipe()
		ca, cb := NewConn(a), NewConn(b)

		errCh := make(chan error, 1)
		go func() {
			n, err := StreamFile(ca, MsgFileChunk, "/config/cache/temp/out.bin", local, chunkSize)
			if err == nil && n != uint64(sz) {
				err = os.ErrInvalid
			}
			_ = ca.Close()
			errCh <- err
		}()

		var got bytes.Buffer
		sawStart, sawFinal := false, false
		for {
			mt, pl, err := cb.ReadFrame()
			if err != nil {
				break
			}
			if mt != MsgFileChunk {
				t.Fatalf("unexpected frame type 0x%02x", mt)
			}
			rel, off, flags, data, err := DecodeFileChunk(pl)
			if err != nil {
				t.Fatalf("DecodeFileChunk: %v", err)
			}
			if rel != "/config/cache/temp/out.bin" {
				t.Fatalf("unexpected relPath %q", rel)
			}
			if off != uint64(got.Len()) {
				t.Fatalf("size=%d offset mismatch: got %d want %d", sz, off, got.Len())
			}
			if flags&FileFlagStart != 0 {
				sawStart = true
			}
			got.Write(data)
			if flags&FileFlagFinal != 0 {
				sawFinal = true
			}
		}
		_ = cb.Close()
		if err := <-errCh; err != nil {
			t.Fatalf("size=%d StreamFile error: %v", sz, err)
		}
		if !sawStart || !sawFinal {
			t.Fatalf("size=%d missing flags: start=%v final=%v", sz, sawStart, sawFinal)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("size=%d byte mismatch: got %d want %d", sz, got.Len(), len(want))
		}
	}
}
