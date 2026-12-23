package gateway

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/keakon/chord-gateway/internal/im"
)

func TestPrivateRotatingLogWriterUsesPrivatePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not enforced on Windows")
	}

	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "gateway.log")
	writer, err := newPrivateRotatingLogWriter(path, 16, 2)
	if err != nil {
		t.Fatalf("newPrivateRotatingLogWriter: %v", err)
	}

	assertPathMode(t, dir, im.PrivateDirMode)
	assertPathMode(t, path, im.PrivateFileMode)

	if _, err := writer.Write([]byte("0123456789abcdef")); err != nil {
		_ = writer.Close()
		t.Fatalf("Write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	assertPathMode(t, path, im.PrivateFileMode)
	assertPathMode(t, path+".1", im.PrivateFileMode)
}

func TestPrivateRotatingLogWriterRestrictsExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not enforced on Windows")
	}

	path := filepath.Join(t.TempDir(), "gateway.log")
	if err := os.WriteFile(path, []byte("existing"), 0o644); err != nil {
		t.Fatalf("write existing log: %v", err)
	}
	writer, err := newPrivateRotatingLogWriter(path, 1024, 2)
	if err != nil {
		t.Fatalf("newPrivateRotatingLogWriter: %v", err)
	}
	defer writer.Close()

	assertPathMode(t, path, im.PrivateFileMode)
}

func TestPrivateRotatingLogWriterRejectsSymlinkWithoutSideEffects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires extra privileges on Windows")
	}

	dir := t.TempDir()
	for _, tc := range []struct {
		name    string
		target  func(t *testing.T) string
		check   func(t *testing.T, target string)
		prepare func(t *testing.T, target string)
	}{
		{
			name: "existing target",
			target: func(t *testing.T) string {
				return filepath.Join(dir, "existing.log")
			},
			prepare: func(t *testing.T, target string) {
				if err := os.WriteFile(target, []byte("existing"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, target string) {
				assertPathMode(t, target, 0o644)
				data, err := os.ReadFile(target)
				if err != nil || string(data) != "existing" {
					t.Fatalf("symlink target changed: data=%q err=%v", data, err)
				}
			},
		},
		{
			name: "missing target",
			target: func(t *testing.T) string {
				return filepath.Join(dir, "missing.log")
			},
			prepare: func(*testing.T, string) {},
			check: func(t *testing.T, target string) {
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatalf("symlink target was created: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target(t)
			tc.prepare(t, target)
			link := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".log")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			writer, err := newPrivateRotatingLogWriter(link, 1024, 2)
			if err == nil {
				_ = writer.Close()
			}
			if err == nil {
				t.Fatal("symlink log path was accepted")
			}
			info, statErr := os.Lstat(link)
			if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("log symlink was replaced: info=%v err=%v", info, statErr)
			}
			tc.check(t, target)
		})
	}
}

func assertPathMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode(%s) = %04o, want %04o", path, got, want)
	}
}
