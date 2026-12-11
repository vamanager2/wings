package filesystem

import (
	"os"
	"path/filepath"
	"testing"
)

// The file manager lists folders with the type of each file, which means opening
// every regular file. On Windows this used to panic.
func TestListDirectory(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	if err := rfs.CreateServerFileFromString("server.properties", "server-port=25565\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rfs.root, "server", "world", "region"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rfs.CreateServerFileFromString(filepath.Join("world", "level.dat"), "\x1f\x8b\x08\x00"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		dir  string
		want []string // names, folders first
		mime map[string]string
	}{
		{"/", []string{"world", "server.properties"}, map[string]string{"world": "inode/directory", "server.properties": "text/plain; charset=utf-8"}},
		{"world", []string{"region", "level.dat"}, map[string]string{"region": "inode/directory", "level.dat": "application/gzip"}},
	} {
		list, err := fs.ListDirectory(tc.dir)
		if err != nil {
			t.Fatalf("ListDirectory(%q): %v", tc.dir, err)
		}
		var names []string
		for _, s := range list {
			names = append(names, s.Name())
			if got := s.Mimetype; got != tc.mime[s.Name()] {
				t.Errorf("%s/%s: mimetype %q, want %q", tc.dir, s.Name(), got, tc.mime[s.Name()])
			}
		}
		if len(names) != len(tc.want) || names[0] != tc.want[0] || names[1] != tc.want[1] {
			t.Errorf("ListDirectory(%q) = %v, want %v", tc.dir, names, tc.want)
		}
	}
}
