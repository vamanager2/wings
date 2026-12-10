package middleware

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"emperror.dev/errors"
	"github.com/stretchr/testify/assert"
)

// A missing file is a 404 however deep in the stack the ENOENT comes from, so clients
// (the Panel's file editor, the Minecraft page) can tell "not there yet" from a failure.
func TestMissingFileIsNotFound(t *testing.T) {
	_, err := os.Open(filepath.Join(t.TempDir(), "whitelist.json"))
	for _, e := range []error{err, errors.WithStack(err), errors.Wrap(err, "openat2 whitelist.json")} {
		status, msg := NewError(e).asFilesystemError()
		assert.Equal(t, http.StatusNotFound, status)
		assert.NotEmpty(t, msg)
	}

	status, _ := NewError(errors.New("something else")).asFilesystemError()
	assert.Zero(t, status)
}
