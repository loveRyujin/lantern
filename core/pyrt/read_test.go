package pyrt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPreparedMissingDoesNotCreateRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent")
	_, err := Config{Root: root}.ReadPrepared(context.Background())
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "venv 未准备") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Fatalf("ReadPrepared 创建了 Root：%v", statErr)
	}
}

func TestReadPreparedRejectsMismatchedMarkerWithoutTouchingIt(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "pyenv", "venv", markerName)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("lock 0000\nbase /usr/bin/python3\nversion 3.12.1\n")
	if err := os.WriteFile(marker, body, 0o644); err != nil {
		t.Fatal(err)
	}
	before := readSnapshot(t, root)
	_, err := Config{Root: root}.ReadPrepared(context.Background())
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "准备标记与当前锁定文件不符") {
		t.Fatalf("err=%v", err)
	}
	if after := readSnapshot(t, root); after != before {
		t.Fatalf("标记树被改写\nbefore %s\nafter %s", before, after)
	}
}

func TestReadPreparedLoadsMarker(t *testing.T) {
	base := writeFakePython(t, t.TempDir(), "3.12.1")
	it, err := inspect(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	venv := filepath.Join(root, "pyenv", "venv")
	if err := os.MkdirAll(filepath.Dir(venvPython(venv)), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(requirementsLock)
	if err := os.WriteFile(filepath.Join(venv, markerName), formatMarker(hex.EncodeToString(sum[:]), it), 0o644); err != nil {
		t.Fatal(err)
	}
	before := readSnapshot(t, root)
	rt, err := Config{Root: root}.ReadPrepared(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rt.Base.Path != it.Path || rt.Base.Version != it.Version || rt.Venv != venv || rt.Python != venvPython(venv) {
		t.Fatalf("rt=%+v want base %s venv %s", rt, it.Path, venv)
	}
	if after := readSnapshot(t, root); after != before {
		t.Fatalf("读标记改写了目录\nbefore %s\nafter %s", before, after)
	}
}

func writeFakePython(t *testing.T, dir, version string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/fake-python.sh")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "python3")
	if err := os.WriteFile(path, body, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".ver", []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readSnapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			b.WriteString("dir " + rel + "\n")
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		b.WriteString("file " + rel + " " + hex.EncodeToString(sum[:]) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}
