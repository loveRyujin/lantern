package ui

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/internal/envcheck"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

func TestSettingsInputBeforeDetectionFinishes(t *testing.T) {
	hold := make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(hold)
		}
	}
	defer release()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("path=%s", r.URL.Path)
		}
		<-hold
		writeEmbed(w, rag.DefaultOllamaDim)
	}))
	defer srv.Close()
	s := newShellEnv(t, session.ScriptedRunner{}, envcheck.Config{
		OllamaBaseURL: srv.URL,
		OllamaTimeout: 5 * time.Second,
		PyrtRoot:      t.TempDir(),
		Python:        filepath.Join(t.TempDir(), "missing-python"),
	})
	tt := tester(s)
	tt.Frame()
	if !tt.HasText("正在检测环境") {
		t.Fatalf("检测还没挡住就结束了：%q", tt.Texts())
	}
	ask(t, tt, "上个月营收")
	tt.Frame()
	if !tt.HasText("已收到") {
		t.Fatalf("检测未完成时不能输入：%q", tt.Texts())
	}
	if tt.HasText("环境有缺项，打开设置") {
		t.Fatal("检测未完成就提示了缺项")
	}
	release()
	waitText(t, tt, "环境有缺项，打开设置")
	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	for _, want := range []string{"Ollama", "就绪", "1024", "Python", "缺失", "没有解释器", "runtime_unavailable", "沙箱", "被 Python 阻塞", "凭据", "不写磁盘", "当前生效", "重新检测"} {
		if !tt.HasText(want) {
			t.Fatalf("设置页缺少 %q，现有 %q", want, tt.Texts())
		}
	}
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("提问框") && !tt.HasText("上个月营收") {
		t.Fatalf("没有回到对话：%q", tt.Texts())
	}
}

func TestSettingsRedetectOllamaStopAndStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	s := newShellEnv(t, session.ScriptedRunner{}, envcheck.Config{
		OllamaBaseURL: "http://" + addr,
		OllamaTimeout: time.Second,
		PyrtRoot:      t.TempDir(),
		Python:        filepath.Join(t.TempDir(), "missing-python"),
	})
	tt := tester(s)
	waitText(t, tt, "环境有缺项，打开设置")
	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	waitText(t, tt, "连不上")
	if !tt.HasText("连不上") || tt.HasText("1024") {
		t.Fatalf("停着的 Ollama 被当成就绪：%q", tt.Texts())
	}
	ln, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("path=%s", r.URL.Path)
		}
		writeEmbed(w, rag.DefaultOllamaDim)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	if err := tt.Click("重新检测"); err != nil {
		t.Fatal(err)
	}
	waitText(t, tt, "1024")
	if tt.HasText("连不上") {
		t.Fatalf("重新检测后仍显示连不上：%q", tt.Texts())
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("重新检测"); err != nil {
		t.Fatal(err)
	}
	waitText(t, tt, "连不上")
	if tt.HasText("1024") {
		t.Fatalf("撤掉 Ollama 后仍显示就绪：%q", tt.Texts())
	}
}

func newShellEnv(t *testing.T, runner session.Runner, cfg envcheck.Config) *shell {
	t.Helper()
	s, err := newShell(t.Context(), Options{
		Workspaces: []session.Workspace{{ID: "星禾"}},
		Runner:     runner,
		Env:        cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitText(t *testing.T, tt interface {
	Frame()
	HasText(string) bool
	Texts() []string
}, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText(want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等不到 %q，现有 %q", want, tt.Texts())
}

func writeEmbed(w http.ResponseWriter, dim int) {
	vec := make([]float64, dim)
	if dim > 0 {
		vec[0] = 1
	}
	body, _ := json.Marshal(map[string]any{"embeddings": [][]float64{vec}})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
