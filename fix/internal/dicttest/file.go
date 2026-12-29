package dicttest

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// NeedFile skips tb if file, which belongs to another module of the
// repository, is missing along with that module: the root module's ZIP, which
// Go makes without the modules nested in it, has none of their files. Missing
// from a module which is there, or from a git checkout, it is left for tb to
// fail on.
func NeedFile(tb testing.TB, file string) {
	tb.Helper()
	if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	dir, err := filepath.Abs(file)
	if err != nil {
		tb.Fatal(err)
	}
	for dir != filepath.Dir(dir) {
		dir = filepath.Dir(dir)
		mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			tb.Fatal(err)
		}
		if !bytes.HasPrefix(mod, []byte("module github.com/sylr/fix2\n")) {
			return
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, fs.ErrNotExist) {
			tb.Skipf("%s is in another module, not here", file)
		}
		return
	}
}
