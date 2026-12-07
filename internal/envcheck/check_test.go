package envcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/errcode"
	"github.com/loveRyujin/lantern/core/pyrt"
	"github.com/loveRyujin/lantern/core/rag"
)

func TestOllamaOutcomesMatchEmbed(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		url := closedLoopback(t)
		assertOllama(t, url, 200*time.Millisecond, func(f Finding, direct error) {
			var unavailable *rag.EmbedderUnavailableError
			if !errors.As(direct, &unavailable) || unavailable.Reason != rag.EmbedderUnreachable {
				t.Fatalf("direct=%v", direct)
			}
			if f.Status != StatusMissing || f.Reason != unavailable.Reason || f.Code != string(errcode.EmbeddingUnavailable) || f.Guidance != unavailable.Guidance {
				t.Fatalf("finding=%+v guidance=%q", f, unavailable.Guidance)
			}
			if strings.Contains(f.Guidance, "ollama pull") {
				t.Fatalf("连不上不应提示 pull：%s", f.Guidance)
			}
		})
	})
	t.Run("model missing", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/embed" {
				t.Errorf("path=%s", r.URL.Path)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"model 'bge-m3' not found, try pulling it first"}`)
		}))
		defer srv.Close()
		assertOllama(t, srv.URL, time.Second, func(f Finding, direct error) {
			var unavailable *rag.EmbedderUnavailableError
			if !errors.As(direct, &unavailable) || unavailable.Reason != rag.EmbedderModelMissing {
				t.Fatalf("direct=%v", direct)
			}
			if f.Status != StatusMissing || f.Reason != rag.EmbedderModelMissing || f.Guidance != unavailable.Guidance || f.Code != string(errcode.EmbeddingUnavailable) {
				t.Fatalf("finding=%+v want %q", f, unavailable.Guidance)
			}
			if !strings.Contains(f.Guidance, "ollama pull bge-m3") {
				t.Fatalf("guidance=%s", f.Guidance)
			}
		})
	})
	t.Run("wrong dimension", func(t *testing.T) {
		srv := embedServer(t, 3)
		defer srv.Close()
		assertOllama(t, srv.URL, time.Second, func(f Finding, direct error) {
			var dim *rag.DimensionError
			if !errors.As(direct, &dim) {
				t.Fatalf("direct=%v", direct)
			}
			if f.Status != StatusUnavailable || f.Reason != "dimension" || !strings.Contains(f.Guidance, dim.Error()) || !strings.Contains(f.Guidance, searchDimensionGuidance) {
				t.Fatalf("finding=%+v dim=%v", f, dim)
			}
			if f.Code == string(errcode.EmbeddingUnavailable) {
				t.Fatal("维度不符不应标成 embedding_unavailable")
			}
		})
	})
	t.Run("ready", func(t *testing.T) {
		srv := embedServer(t, rag.DefaultOllamaDim)
		defer srv.Close()
		assertOllama(t, srv.URL, time.Second, func(f Finding, direct error) {
			if direct != nil || f.Status != StatusReady || !strings.Contains(f.Guidance, "1024") {
				t.Fatalf("finding=%+v direct=%v", f, direct)
			}
		})
	})
}

func TestOllamaTimeoutIsBounded(t *testing.T) {
	// 客户端超时后请求上下文不一定会立刻拆掉服务端连接。用这个通道放行 handler，
	// 避免 httptest.Server.Close 一直等它返回。
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
		case <-release:
		case <-timer.C:
		}
	}))
	defer srv.Close()
	defer close(release)
	cfg := Config{OllamaBaseURL: srv.URL, OllamaTimeout: 200 * time.Millisecond, PyrtRoot: t.TempDir(), Python: missingPython(t)}
	start := time.Now()
	report, err := Check(context.Background(), cfg)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if report.Ollama.Status != StatusError || report.Ollama.Reason != "timeout" || report.Ollama.Guidance != timeoutGuidance {
		t.Fatalf("ollama=%+v", report.Ollama)
	}
	if elapsed < 150*time.Millisecond || elapsed > time.Second {
		t.Fatalf("elapsed=%s", elapsed)
	}
	if DefaultOllamaTimeout != 3*time.Second {
		t.Fatalf("default=%s", DefaultOllamaTimeout)
	}
}

func TestOllamaDoesNotDialOffLoopback(t *testing.T) {
	start := time.Now()
	report, err := Check(context.Background(), Config{
		OllamaBaseURL: "http://192.0.2.1:11434",
		PyrtRoot:      t.TempDir(),
		Python:        missingPython(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Ollama.Status != StatusError || !strings.Contains(report.Ollama.Guidance, "回环") {
		t.Fatalf("%+v", report.Ollama)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("非回环地址被拨号，耗时 %s", time.Since(start))
	}
}

func TestPythonOutcomesMatchPyrtAndDoNotMutate(t *testing.T) {
	t.Run("no interpreter", func(t *testing.T) {
		root := t.TempDir()
		cfg := Config{PyrtRoot: root, Python: filepath.Join(root, "missing-python")}
		assertPython(t, cfg, StatusMissing, "detect")
		if _, err := os.Stat(filepath.Join(root, "pyenv")); !os.IsNotExist(err) {
			t.Fatal("检测创建了 pyenv")
		}
		if _, err := os.Stat(filepath.Join(root, ".pyrt.lock")); !os.IsNotExist(err) {
			t.Fatal("检测创建了锁文件")
		}
	})
	t.Run("version too old", func(t *testing.T) {
		py := fakePython(t, "3.9.1")
		root := t.TempDir()
		cfg := Config{PyrtRoot: root, Python: py}
		f := assertPython(t, cfg, StatusMissing, "version")
		if !strings.Contains(f.Guidance, "低于 3.10") || strings.Contains(f.Guidance, "venv 未准备") {
			t.Fatalf("guidance=%s", f.Guidance)
		}
	})
	t.Run("venv missing", func(t *testing.T) {
		py := fakePython(t, "3.12.1")
		root := t.TempDir()
		cfg := Config{PyrtRoot: root, Python: py}
		f := assertPython(t, cfg, StatusMissing, "venv")
		if !strings.Contains(f.Detail, "venv 未准备") || strings.Contains(f.Guidance, "低于 3.10") {
			t.Fatalf("finding=%+v", f)
		}
		if !strings.Contains(f.Guidance, pythonRuntimeGuidance) || !strings.Contains(f.Guidance, PrepareCommand(root)) {
			t.Fatalf("guidance=%s", f.Guidance)
		}
	})
	t.Run("marker mismatch", func(t *testing.T) {
		py := fakePython(t, "3.12.1")
		root := t.TempDir()
		marker := filepath.Join(root, "pyenv", "venv", ".lantern-requirements.sha256")
		if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
			t.Fatal(err)
		}
		body := []byte("lock 0000\nbase " + py + "\nversion 3.12.1\n")
		if err := os.WriteFile(marker, body, 0o644); err != nil {
			t.Fatal(err)
		}
		before := treeSnapshot(t, root)
		f := assertPython(t, Config{PyrtRoot: root, Python: py}, StatusUnavailable, "marker")
		if !strings.Contains(f.Detail, "准备标记与当前锁定文件不符") || strings.Contains(f.Guidance, "venv 未准备") {
			t.Fatalf("finding=%+v", f)
		}
		if after := treeSnapshot(t, root); after != before {
			t.Fatalf("目录被改写\n%s\n%s", before, after)
		}
	})
}

func TestSandboxBlockedWhenPythonMissingDoesNotRun(t *testing.T) {
	temp := t.TempDir()
	root := t.TempDir()
	report, err := Check(context.Background(), Config{
		PyrtRoot:      root,
		Python:        filepath.Join(root, "missing-python"),
		OllamaBaseURL: closedLoopback(t),
		OllamaTimeout: 200 * time.Millisecond,
		SandboxTemp:   temp,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Python.Status == StatusReady || report.Sandbox.Status != StatusBlocked || report.Sandbox.Code != "" {
		t.Fatalf("python=%+v sandbox=%+v", report.Python, report.Sandbox)
	}
	entries, err := os.ReadDir(temp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("Python 未就绪时仍创建了沙箱目录：%v", entries)
	}
}

func TestCheckSourceDoesNotCallEnsure(t *testing.T) {
	for _, name := range []string{"check.go", "doc.go", filepath.Join("..", "..", "core", "pyrt", "read.go")} {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), ".Ensure(") {
			t.Fatalf("%s 调用了 Ensure", name)
		}
	}
}

func TestOllamaStopStartAndRemove(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	url := "http://" + addr
	root := t.TempDir()
	cfg := Config{OllamaBaseURL: url, OllamaTimeout: time.Second, PyrtRoot: root, Python: filepath.Join(root, "missing-python")}
	down, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if down.Ollama.Status != StatusMissing || down.Ollama.Reason != rag.EmbedderUnreachable {
		t.Fatalf("down=%+v", down.Ollama)
	}
	ln, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: embedHandler(rag.DefaultOllamaDim)}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	up, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if up.Ollama.Status != StatusReady {
		t.Fatalf("up=%+v", up.Ollama)
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if again.Ollama.Status != StatusMissing || again.Ollama.Reason != rag.EmbedderUnreachable {
		t.Fatalf("again=%+v", again.Ollama)
	}
}

func assertOllama(t *testing.T, base string, timeout time.Duration, want func(Finding, error)) {
	t.Helper()
	root := t.TempDir()
	cfg := Config{OllamaBaseURL: base, OllamaTimeout: timeout, PyrtRoot: root, Python: filepath.Join(root, "missing-python")}
	report, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	emb, err := rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(base), rag.WithOllamaDim(rag.DefaultOllamaDim))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, direct := emb.Embed(ctx, []string{ProbeText})
	want(report.Ollama, direct)
}

func assertPython(t *testing.T, cfg Config, status Status, reason string) Finding {
	t.Helper()
	before := ""
	if st, err := os.Stat(cfg.PyrtRoot); err == nil && st.IsDir() {
		before = treeSnapshot(t, cfg.PyrtRoot)
	}
	report, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	direct := directPython(t, cfg)
	f := report.Python
	if f.Status != status || f.Reason != reason {
		t.Fatalf("status=%s/%s reason=%s/%s detail=%s", f.Status, status, f.Reason, reason, f.Detail)
	}
	if direct == nil {
		t.Fatal("生产函数成功，检测却失败")
	}
	if f.Detail != direct.Error() {
		t.Fatalf("detail=%s\nprod=%s", f.Detail, direct.Error())
	}
	if code, ok := errcode.CodeOf(direct); ok && f.Code != string(code) {
		t.Fatalf("code=%s prod=%s", f.Code, code)
	}
	if !strings.Contains(f.Guidance, pythonRuntimeGuidance) {
		t.Fatalf("guidance=%s", f.Guidance)
	}
	if before != "" {
		if after := treeSnapshot(t, cfg.PyrtRoot); after != before {
			t.Fatalf("pyrt 目录被改写\n%s\n%s", before, after)
		}
	}
	if report.Sandbox.Status != StatusBlocked {
		t.Fatalf("sandbox=%+v", report.Sandbox)
	}
	return f
}

func directPython(t *testing.T, cfg Config) error {
	t.Helper()
	py := pyrt.Config{Root: cfg.PyrtRoot, Python: cfg.Python, SearchPaths: cfg.SearchPaths}
	if _, err := py.Detect(context.Background()); err != nil {
		return err
	}
	rt, err := py.ReadPrepared(context.Background())
	if err != nil {
		return err
	}
	return pyrt.ValidatePrepared(context.Background(), rt)
}

func embedServer(t *testing.T, dim int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("path=%s", r.URL.Path)
		}
		embedHandler(dim).ServeHTTP(w, r)
	}))
}

func embedHandler(dim int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vec := make([]float64, dim)
		if dim > 0 {
			vec[0] = 1
		}
		body, _ := json.Marshal(map[string]any{"embeddings": [][]float64{vec}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
}

func closedLoopback(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

func missingPython(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "missing-python")
}

func fakePython(t *testing.T, version string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "core", "pyrt", "testdata", "fake-python.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "python3")
	if err := os.WriteFile(path, body, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".ver", []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func treeSnapshot(t *testing.T, root string) string {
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
		if info.Mode()&os.ModeSymlink != 0 {
			b.WriteString("link " + rel + "\n")
			return nil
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
