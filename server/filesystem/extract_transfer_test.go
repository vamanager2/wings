package filesystem

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// A server being transferred keeps all of its files, including ones the
// denylist would refuse to write.
func TestExtractTransferKeepsDenylistedFiles(t *testing.T) {
	// NewFs sets up the configuration the filesystem reads.
	_, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	root := filepath.Join(rfs.root, "server")
	fs, err := New(root, 0, []string{"denied.txt"})
	require.NoError(t, err)
	fs.isTest = true

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{"allowed.txt": "allowed", "denied.txt": "denied"} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	require.NoError(t, fs.ExtractTransfer(context.Background(), &buf))

	for _, name := range []string{"allowed.txt", "denied.txt"} {
		_, err := os.Stat(filepath.Join(root, name))
		require.NoError(t, err, name)
	}
}

// The target node checks the transfer with a SHA-256 of the bytes it extracted, so
// extraction must read the whole stream, trailing padding included, or every transfer
// fails with "checksums don't match".
func TestExtractTransferReadsTheWholeStream(t *testing.T) {
	src, srcRoot := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(srcRoot.root) })
	require.NoError(t, srcRoot.CreateServerFileFromString("server.properties", "server-port=25565\n"))
	require.NoError(t, os.MkdirAll(filepath.Join(srcRoot.root, "server", "world"), 0o755))
	require.NoError(t, srcRoot.CreateServerFile(filepath.Join("world", "level.dat"), bytes.Repeat([]byte{7}, 70000)))

	var stream bytes.Buffer
	require.NoError(t, (&Archive{Filesystem: src}).Stream(context.Background(), &stream))
	want := sha256.Sum256(stream.Bytes())

	dst, dstRoot := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(dstRoot.root) })
	h := sha256.New()
	// Over the network the archive arrives in small reads; one byte at a time is the
	// worst case for what the extractor has buffered when the tar stream ends.
	require.NoError(t, dst.ExtractTransfer(context.Background(), io.TeeReader(iotest.OneByteReader(&stream), h)))

	require.Equal(t, hex.EncodeToString(want[:]), hex.EncodeToString(h.Sum(nil)), "hash of the bytes extraction read")
	b, err := os.ReadFile(filepath.Join(dstRoot.root, "server", "world", "level.dat"))
	require.NoError(t, err)
	require.Len(t, b, 70000)
}
