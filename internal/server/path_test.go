package server

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"strings"
	"testing"
)

func TestInsideOrEqual(t *testing.T) {
	cases := []struct {
		p, root string
		want    bool
	}{
		{"/sandbox", "/sandbox", true},
		{"/sandbox/a", "/sandbox", true},
		{"/sandbox/a/b", "/sandbox", true},
		{"/sandbox2", "/sandbox", false},
		{"/sandbox-evil", "/sandbox", false},
		{"/etc/passwd", "/sandbox", false},
		{"/anywhere", "/", true},
	}
	for _, c := range cases {
		if got := insideOrEqual(c.p, c.root); got != c.want {
			t.Errorf("insideOrEqual(%q, %q) = %v, want %v", c.p, c.root, got, c.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"simple":      "'simple'",
		"a b":         "'a b'",
		"it's":        `'it'\''s'`,
		"$(rm -rf /)": "'$(rm -rf /)'",
		"`x`":         "'`x`'",
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseGrepLine(t *testing.T) {
	m := parseGrepLine("/sandbox/main.go:42:func main() {")
	if m.File != "/sandbox/main.go" || m.Line != 42 || m.Text != "func main() {" {
		t.Fatalf("unexpected parse: %+v", m)
	}
	// Content containing colons must survive.
	m = parseGrepLine("/a.txt:3:key: value")
	if m.Text != "key: value" {
		t.Fatalf("unexpected text: %q", m.Text)
	}
}

func TestCapBuffer(t *testing.T) {
	b := newCapBuffer(5)
	n, err := b.Write([]byte("hello world"))
	if err != nil || n != 11 {
		t.Fatalf("write returned %d, %v", n, err)
	}
	if b.String() != "hello" || !b.Truncated() {
		t.Fatalf("unexpected buffer %q truncated=%v", b.String(), b.Truncated())
	}
}

func TestFileType(t *testing.T) {
	if got := fileType(0); got != "file" {
		t.Errorf("regular file: %q", got)
	}
}

func TestGzipRoundTrip(t *testing.T) {
	// Mirrors what readFileGzip decodes on the client side.
	orig := strings.Repeat("the quick brown fox\n", 5000)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(orig)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	enc := base64.StdEncoding.EncodeToString(buf.Bytes())
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != orig {
		t.Fatalf("round trip mismatch: got %d bytes", len(got))
	}
	if buf.Len() >= len(orig)/2 {
		t.Fatalf("expected strong compression, got %d from %d", buf.Len(), len(orig))
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"":          "host",
		"dev":       "dev",
		"my-host_1": "my-host_1",
		"../etc":    "___etc",
		"a b/c":     "a_b_c",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseGitStatus(t *testing.T) {
	out := parseGitStatus(" M index.html\n?? new.go\nA  staged.txt\nD  gone.txt\n\n")
	want := []GitChange{
		{Status: "M", Path: "index.html"},
		{Status: "??", Path: "new.go"},
		{Status: "A", Path: "staged.txt"},
		{Status: "D", Path: "gone.txt"},
	}
	if len(out) != len(want) {
		t.Fatalf("got %d changes, want %d: %+v", len(out), len(want), out)
	}
	for i := range want {
		if out[i] != want[i] {
			t.Errorf("change[%d] = %+v, want %+v", i, out[i], want[i])
		}
	}
}

func TestRelToRoot(t *testing.T) {
	cases := []struct{ file, root, want string }{
		{"/srv/sandbox/pkg/main.go", "/srv/sandbox", "pkg/main.go"},
		{"/srv/sandbox", "/srv/sandbox", "/srv/sandbox"},
		{"/srv/sandbox2/x", "/srv/sandbox", "/srv/sandbox2/x"}, // sibling, not inside
		{"/other/x", "/srv/sandbox", "/other/x"},
		{"/srv/sandbox/a", "/srv/sandbox/", "a"},
	}
	for _, c := range cases {
		if got := relToRoot(c.file, c.root); got != c.want {
			t.Errorf("relToRoot(%q,%q)=%q want %q", c.file, c.root, got, c.want)
		}
	}
}
