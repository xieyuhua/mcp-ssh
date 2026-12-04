package server

import "testing"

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
