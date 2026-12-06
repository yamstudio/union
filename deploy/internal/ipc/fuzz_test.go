package ipc

import (
	"bufio"
	"bytes"
	"testing"
)

func FuzzReadLine(f *testing.F) {
	f.Add([]byte("{}\n"))
	f.Add([]byte("no newline"))
	f.Add(bytes.Repeat([]byte("a"), maxLine+10))
	f.Add([]byte("\r\n\n\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		for _, size := range []int{16, 4096, maxLine + 1} {
			out, err := readLine(bufio.NewReaderSize(bytes.NewReader(in), size))
			if err != nil {
				continue
			}
			if len(out) > maxLine || bytes.ContainsRune(out, '\n') {
				t.Fatalf("size %d: %d bytes, newline %v", size, len(out), bytes.ContainsRune(out, '\n'))
			}
		}
	})
}
