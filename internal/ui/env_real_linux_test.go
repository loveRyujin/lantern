//go:build linux && amd64

package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	"github.com/loveRyujin/lantern/core/sandbox"
	"github.com/loveRyujin/lantern/internal/envcheck"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

// 真实 Landlock、显式 Ensure 过的 venv、回环上的 Ollama。
// 检测结果逐项对照生产 Embed / ValidatePrepared / sandbox.Run，再从设置页点「重新检测」。
func TestEnvRealReadyFailureAndRedetect(t *testing.T) {
	if os.Getenv("SANDBOX_REQUIRE_REAL") != "1" || os.Getenv("SANDBOX_REAL_PACKAGES") != "1" {
		t.Skip("真实沙箱和已准备 venv 需要 SANDBOX_REQUIRE_REAL=1 与 SANDBOX_REAL_PACKAGES=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("path=%s", r.URL.Path)
		}
		writeEmbed(w, rag.DefaultOllamaDim)
	}))
	defer srv.Close()

	pyrtRoot := filepath.Join(t.TempDir(), "pyrt")
	cfg := envcheck.Config{PyrtRoot: pyrtRoot, OllamaBaseURL: srv.URL, OllamaTimeout: 3 * time.Second}
	missing, err := envcheck.Check(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if missing.Python.Status != envcheck.StatusMissing || missing.Python.Reason != "venv" || missing.Sandbox.Status != envcheck.StatusBlocked {
		t.Fatalf("未准备时 python=%+v sandbox=%+v", missing.Python, missing.Sandbox)
	}
	if _, statErr := os.Stat(pyrtRoot); !os.IsNotExist(statErr) {
		t.Fatalf("检测创建了运行时目录：%v", statErr)
	}
	emb, err := rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emb.Embed(ctx, []string{envcheck.ProbeText}); err != nil || missing.Ollama.Status != envcheck.StatusReady {
		t.Fatalf("ollama finding=%+v embed=%v", missing.Ollama, err)
	}

	rt, err := (pyrt.Config{Root: pyrtRoot}).Ensure(ctx)
	if err != nil {
		t.Fatalf("显式准备失败：%v", err)
	}
	before := hashTree(t, pyrtRoot)
	ready, err := envcheck.Check(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if after := hashTree(t, pyrtRoot); after != before {
		t.Fatalf("检测改写了 pyenv\n%s\n%s", before, after)
	}
	if ready.Ollama.Status != envcheck.StatusReady || ready.Python.Status != envcheck.StatusReady || ready.Sandbox.Status != envcheck.StatusReady {
		t.Fatalf("ready=%+v", ready)
	}
	if err := pyrt.ValidatePrepared(ctx, rt); err != nil {
		t.Fatalf("生产校验和检测不一致：%v", err)
	}
	release, err := pyrt.AcquirePrepared(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	result, err := sandbox.New(sandbox.Config{}).Run(ctx, sandbox.Spec{
		Code: envcheck.SandboxProbeCode,
		Runtime: sandbox.Runtime{
			Python: rt.Python, PyRoot: rt.Base.Stdlib, Venv: rt.Venv,
		},
		Limits: sandbox.Limits{CPU: 5 * time.Second, Wall: 15 * time.Second},
	})
	release()
	if err != nil || strings.TrimSpace(result.Stdout) != "lantern-sandbox-ok" {
		t.Fatalf("直接沙箱自检 result=%+v err=%v", result, err)
	}

	s := newShellEnv(t, session.ScriptedRunner{}, cfg)
	tt := tester(s)
	waitEnv(t, s, tt, func(report envcheck.Report, ready, running bool) bool {
		return ready && !running && report.Sandbox.Status == envcheck.StatusReady && report.Python.Status == envcheck.StatusReady
	})
	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	for _, want := range []string{"Ollama", "Python", "沙箱", "就绪", "重新检测"} {
		if !tt.HasText(want) {
			t.Fatalf("设置页缺少 %q，现有 %q", want, tt.Texts())
		}
	}
	if hashTree(t, pyrtRoot) != before {
		t.Fatal("窗口里的检测改写了 pyenv")
	}
	if err := os.Remove(rt.Python); err != nil {
		t.Fatal(err)
	}
	wantErr := pyrt.ValidatePrepared(ctx, rt)
	if wantErr == nil {
		t.Fatal("删掉 venv 解释器后生产校验仍成功")
	}
	if err := tt.Click("重新检测"); err != nil {
		t.Fatal(err)
	}
	var got envcheck.Report
	waitEnv(t, s, tt, func(report envcheck.Report, ready, running bool) bool {
		if ready && !running && report.Python.Status == envcheck.StatusUnavailable {
			got = report
			return true
		}
		return false
	})
	if got.Python.Status != envcheck.StatusUnavailable || got.Python.Detail != wantErr.Error() || got.Python.Code != string(errcode.RuntimeUnavailable) {
		t.Fatalf("python=%+v want %v", got.Python, wantErr)
	}
	if got.Sandbox.Status != envcheck.StatusBlocked {
		t.Fatalf("删掉解释器后沙箱应被 Python 阻塞，实际 %+v", got.Sandbox)
	}
	if !tt.HasText("被 Python 阻塞") || !strings.Contains(got.Python.Guidance, "Python 环境不可用，请先显式准备运行环境") {
		t.Fatalf("页面=%q guidance=%s", tt.Texts(), got.Python.Guidance)
	}
}

func waitEnv(t *testing.T, s *shell, tt interface{ Frame() }, ready func(envcheck.Report, bool, bool) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		tt.Frame()
		report, done, running := s.envSnapshot()
		if ready(report, done, running) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	report, done, running := s.envSnapshot()
	t.Fatalf("环境检测没有进入预期状态 ready=%v running=%v report=%+v", done, running, report)
}

func hashTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if info.IsDir() {
			b.WriteString("dir " + rel + "\n")
			return nil
		}
		if !info.Mode().IsRegular() {
			b.WriteString("other " + rel + "\n")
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
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return b.String()
}
