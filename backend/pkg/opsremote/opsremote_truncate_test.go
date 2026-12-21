package opsremote

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestLimitedWriter_ReportsFullConsumptionPastLimit(t *testing.T) {
	var buf bytes.Buffer
	writer := &limitedWriter{buf: &buf, remaining: 16}

	payload := strings.Repeat("a", 40)
	copied, err := io.Copy(writer, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("io.Copy returned an error while truncating: %v", err)
	}
	if copied != int64(len(payload)) {
		t.Fatalf("io.Copy copied %d bytes, want %d", copied, len(payload))
	}
	if buf.Len() != 16 {
		t.Fatalf("buffered %d bytes, want the 16-byte limit", buf.Len())
	}
	if buf.String() != strings.Repeat("a", 16) {
		t.Fatalf("buffered content is %q", buf.String())
	}

	if n, err := writer.Write([]byte("more")); err != nil || n != 4 {
		t.Fatalf("a write past the limit returned (%d, %v), want (4, nil)", n, err)
	}
	if buf.Len() != 16 {
		t.Fatalf("buffer grew past the limit to %d bytes", buf.Len())
	}
}

func TestLimitedWriter_AWriteThatStraddlesTheLimitIsNotShort(t *testing.T) {
	var buf bytes.Buffer
	writer := &limitedWriter{buf: &buf, remaining: 10}

	if n, err := writer.Write([]byte("1234567890")); err != nil || n != 10 {
		t.Fatalf("filling the limit returned (%d, %v), want (10, nil)", n, err)
	}

	chunk := []byte("0123456789abcdef")
	if n, err := writer.Write(chunk); err != nil || n != len(chunk) {
		t.Fatalf("a chunk past the limit returned (%d, %v), want (%d, nil)", n, err, len(chunk))
	}
	if buf.String() != "1234567890" {
		t.Fatalf("buffered content is %q", buf.String())
	}
}
