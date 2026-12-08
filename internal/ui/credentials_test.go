package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"
	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/events"
	"github.com/loveRyujin/lantern/core/llm"
	"github.com/loveRyujin/lantern/core/workspace"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

func TestCredentialValidationDoesNotStore(t *testing.T) {
	book := NewCredentialBook(func() error { return errors.ErrUnsupported })
	book.noteProbe(false, errors.ErrUnsupported)
	for _, raw := range []string{"", "  ", " key ", "bad\nkey", "nul\x00key", strings.Repeat("a", mygo.MaxSecretSize+1)} {
		err := book.Save(raw)
		if err == nil || !strings.Contains(err.Error(), "没有写入") {
			t.Fatalf("长度 %d 的非法 Key 被接受：%v", len(raw), err)
		}
	}
	if book.Status().HasMemory || book.Status().Source != sourceNone {
		t.Fatalf("非法输入写入了内存：%+v", book.Status())
	}
	if err := book.Save("  kept-key-0123456789"); err == nil || book.Status().HasMemory {
		t.Fatal("首尾空白被静默去掉了")
	}
	good := "kept-key-0123456789"
	if err := book.Save(good); err != nil {
		t.Fatal(err)
	}
	if err := book.Save("  " + good); err == nil {
		t.Fatal("替换时接受了空白")
	}
	snap := book.snapshot()
	got, err := snap.Get(t.Context(), llm.DefaultSecretName)
	if err != nil || got != good {
		t.Fatal("空白替换改掉了原来的 Key")
	}
}

func TestSystemSecretsProbe(t *testing.T) {
	err := probeMygoSecrets()
	if os.Getenv("GITHUB_ACTIONS") == "true" && !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Linux CI 上应拿到真实的 ErrUnsupported，得到 %v", err)
	}
	if err != nil && !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("探测失败：%v", err)
	}
	if errors.Is(err, mygo.ErrSecretNotFound) {
		t.Fatal("未找到被当成了探测失败")
	}
}

func TestSaveDoesNotWriteSystemSecrets(t *testing.T) {
	secret := "lkc2-store-0123456789abcdef"
	before, beforeErr := mygo.Secrets.Get(llm.DefaultSecretName)
	wipeBytes(before)
	if beforeErr != nil && !errors.Is(beforeErr, mygo.ErrSecretNotFound) && !errors.Is(beforeErr, errors.ErrUnsupported) {
		t.Fatalf("探测前读取失败：%v", beforeErr)
	}
	book := NewCredentialBook(nil)
	if err := book.Save(secret); err != nil {
		t.Fatal(err)
	}
	after, afterErr := mygo.Secrets.Get(llm.DefaultSecretName)
	defer wipeBytes(after)
	if bytes.Contains(after, []byte(secret)) {
		t.Fatal("内存保存写进了系统凭据库")
	}
	if afterErr != nil && !errors.Is(afterErr, mygo.ErrSecretNotFound) && !errors.Is(afterErr, errors.ErrUnsupported) {
		t.Fatalf("保存后读取失败：%v", afterErr)
	}
	if beforeErr == nil && afterErr != nil {
		t.Fatal("保存把已有的系统凭据弄丢了")
	}
}

func TestUIDoesNotPersistSecrets(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(body)
		if strings.Contains(text, "Secrets.Set") || strings.Contains(text, "Secrets.Delete") {
			t.Errorf("%s 调用了系统凭据库写入或删除", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCredentialLoopEmptyMemoryAndEnv(t *testing.T) {
	clearKeyEnv(t)
	secret := "lkc2-empty-0123456789abcdef"
	up := newUpstream(t)
	book := unsupportedBook()
	lr, tool, _, root := newCredRunner(t, book, up.url)
	_, err := runCredAsk(t, lr, nil, "run-empty", "空凭据", false)
	if !errors.Is(err, llm.ErrMissingAPIKey) || tool.N() != 0 || up.calls() != 0 {
		t.Fatalf("err=%v tool=%d calls=%d", err, tool.N(), up.calls())
	}
	if !strings.Contains(err.Error(), llm.MissingAPIKeyMessage) {
		t.Fatal("空凭据错误里没有和设置页相同的那一句")
	}
	assertNoSecret(t, root, secret)
	if book.Status().SourceLabel != labelSourceNone {
		t.Fatal(book.Status().SourceLabel)
	}
}

func TestCredentialLoopMemoryKeyRunsTool(t *testing.T) {
	clearKeyEnv(t)
	secret := "lkc2-memory-0123456789abcdef"
	up := newUpstream(t)
	up.replyTool("export_data", `{"object":"contacts","fields":["name"]}`, "call-export")
	book := unsupportedBook()
	lr, tool, waiter, root := newCredRunner(t, book, up.url)
	filesBefore := snapshotFiles(t, root)
	if err := book.Save(secret); err != nil {
		t.Fatal(err)
	}
	if snapshotFiles(t, root) != filesBefore {
		t.Fatal("保存 Key 改变了数据目录里的文件")
	}
	if book.Status().SourceLabel != labelSourceMemory {
		t.Fatal(book.Status().SourceLabel)
	}
	res, err := runCredAsk(t, lr, waiter, "run-memory", "导出联系人", true)
	if err != nil || res.RunState != "completed" || tool.N() != 1 || up.calls() != 2 {
		t.Fatalf("state=%s err=%v tool=%d calls=%d", res.RunState, err, tool.N(), up.calls())
	}
	up.assertAllBearer(t, secret)
	up.assertGrok(t, secret)
	assertNoSecret(t, root, secret)
	if texts := up.bodies(); bytes.Contains(bytes.Join(texts, nil), []byte(secret)) {
		t.Fatal("请求正文含有 Key")
	}
}

func TestCredentialLoopReplaceDeleteAndInFlight(t *testing.T) {
	clearKeyEnv(t)
	first := "lkc2-first-0123456789abcdef"
	second := "lkc2-second-0123456789abcde"
	up := newUpstream(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	up.blockFirst = func() {
		once.Do(func() { close(entered) })
		<-release
	}
	book := unsupportedBook()
	lr, _, _, root := newCredRunner(t, book, up.url)
	if err := book.Save(first); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := runCredAsk(t, lr, nil, "run-flight", "在途提问", false)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("在途请求没有发出")
	}
	book.Clear()
	if err := book.Save(second); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("在途运行被新 Key 影响了：%v", err)
	}
	if up.calls() != 1 {
		t.Fatalf("calls=%d", up.calls())
	}
	up.assertAllBearer(t, first)
	res, err := runCredAsk(t, lr, nil, "run-replaced", "换过的 Key", false)
	if err != nil || res.RunState != "completed" || up.calls() != 2 {
		t.Fatalf("state=%s err=%v calls=%d", res.RunState, err, up.calls())
	}
	if got := up.authAt(1); got != "Bearer "+second {
		t.Fatalf("替换后 Authorization 长度 %d，期望 %d", len(got), len("Bearer "+second))
	}
	book.Clear()
	_, err = runCredAsk(t, lr, nil, "run-deleted", "删掉之后", false)
	if !errors.Is(err, llm.ErrMissingAPIKey) || up.calls() != 2 {
		t.Fatalf("err=%v calls=%d", err, up.calls())
	}
	if !strings.Contains(err.Error(), llm.MissingAPIKeyMessage) {
		t.Fatal("删除后的错误没有那一句指引")
	}
	assertNoSecret(t, root, first)
	assertNoSecret(t, root, second)
}

func TestCredentialLoopEnvOverridesMemory(t *testing.T) {
	clearKeyEnv(t)
	memory := "lkc2-mem-0123456789abcdef"
	fromEnv := "lkc2-env-0123456789abcdef"
	up := newUpstream(t)
	book := unsupportedBook()
	if err := book.Save(memory); err != nil {
		t.Fatal(err)
	}
	t.Setenv(llm.EnvAPIKey, "  "+fromEnv+" ")
	if book.Status().SourceLabel != labelSourceEnv || book.Status().EnvName != llm.EnvAPIKey || !book.Status().HasMemory {
		t.Fatalf("%+v", book.Status())
	}
	if !strings.Contains(book.Status().Extra, "环境变量优先") {
		t.Fatal(book.Status().Extra)
	}
	lr, _, _, _ := newCredRunner(t, book, up.url)
	res, err := runCredAsk(t, lr, nil, "run-env", "环境变量优先", false)
	if err != nil || res.RunState != "completed" {
		t.Fatalf("state=%s err=%v", res.RunState, err)
	}
	up.assertAllBearer(t, fromEnv)
	t.Setenv(llm.EnvAPIKey, "")
	t.Setenv(llm.EnvAPIKeyAlias, fromEnv)
	if name, err := llm.EnvAPIKeyName(os.LookupEnv); err != nil || name != llm.EnvAPIKeyAlias {
		t.Fatalf("alias name=%s err=%v", name, err)
	}
	res, err = runCredAsk(t, lr, nil, "run-alias", "别名优先于内存", false)
	if err != nil || res.RunState != "completed" || up.calls() != 2 {
		t.Fatalf("state=%s err=%v calls=%d", res.RunState, err, up.calls())
	}
	if got := up.authAt(1); got != "Bearer "+fromEnv {
		t.Fatalf("别名 Authorization 长度 %d", len(got))
	}
}

func TestSettingsCredentialDrivesGrokLoop(t *testing.T) {
	clearKeyEnv(t)
	secret := "lkc2-ui-0123456789abcdef"
	replaced := "lkc2-ui2-0123456789abcdef"
	up := newUpstream(t)
	book := unsupportedBook()
	root := t.TempDir()
	h, err := workspace.Create(t.Context(), root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	lr := &session.LoopRunner{
		Root:        root,
		Waiter:      session.NewWaiter(),
		Tool:        session.NewExportCounter(),
		NewProvider: (GrokFactory{Book: book, BaseURL: up.url}).New,
	}
	s, err := newShell(t.Context(), Options{
		Root:        root,
		Workspaces:  []session.Workspace{{ID: "星禾"}},
		Runner:      lr,
		Env:         isolatedEnv(t),
		Credentials: book,
	})
	if err != nil {
		t.Fatal(err)
	}
	tt := mygoui.NewTester(s.view, 1080, 1400)
	waitText(t, tt, "环境有缺项，打开设置")
	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	waitText(t, tt, "不写磁盘")
	waitText(t, tt, "当前生效："+labelSourceNone)
	waitText(t, tt, "ErrUnsupported")
	waitText(t, tt, llm.MissingAPIKeyMessage)
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	ask(t, tt, "还没有 Key")
	waitText(t, tt, "missing_api_key")
	waitText(t, tt, llm.MissingAPIKeyMessage)
	if up.calls() != 0 {
		t.Fatalf("空凭据打到了上游：%d", up.calls())
	}

	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	clickText(t, tt, "API Key")
	tt.Type(" " + secret + " ")
	clickText(t, tt, "保存到本次运行")
	tt.Frame()
	waitText(t, tt, "没有写入")
	if book.Status().HasMemory {
		t.Fatal("界面接受了首尾空白")
	}
	clickText(t, tt, "API Key")
	tt.Type(secret)
	clickText(t, tt, "保存到本次运行")
	tt.Frame()
	tt.Frame()
	waitText(t, tt, "当前生效："+labelSourceMemory)
	if joined := strings.Join(tt.Texts(), "\n"); strings.Contains(joined, secret) {
		t.Fatal("设置页界面树里出现了 Key")
	}
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	ask(t, tt, "用内存里的 Key")
	waitText(t, tt, "凭据已到达模型")
	if up.calls() != 1 {
		t.Fatalf("calls=%d", up.calls())
	}
	up.assertAllBearer(t, secret)
	if strings.Join(tt.Texts(), "\n") != "" && strings.Contains(strings.Join(tt.Texts(), "\n"), secret) {
		t.Fatal("对话界面树里出现了 Key")
	}

	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	clickText(t, tt, "API Key")
	tt.Type(replaced)
	clickText(t, tt, "保存到本次运行")
	tt.Frame()
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	ask(t, tt, "换一把 Key")
	waitText(t, tt, "凭据已到达模型")
	if got := up.authAt(1); got != "Bearer "+replaced {
		t.Fatalf("界面替换后 Authorization 长度 %d，期望 %d", len(got), len("Bearer "+replaced))
	}

	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	clickText(t, tt, "清除内存中的 Key")
	tt.Frame()
	waitText(t, tt, "当前生效："+labelSourceNone)
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	ask(t, tt, "删掉之后再问")
	waitText(t, tt, "missing_api_key")
	waitText(t, tt, llm.MissingAPIKeyMessage)
	if up.calls() != 2 {
		t.Fatalf("删除后仍打到了上游：%d", up.calls())
	}
	assertNoSecret(t, root, secret)
	assertNoSecret(t, root, replaced)
}

func TestSettingsCredentialRedetect(t *testing.T) {
	clearKeyEnv(t)
	var probeErr error = errors.ErrUnsupported
	var mu sync.Mutex
	book := NewCredentialBook(func() error {
		mu.Lock()
		defer mu.Unlock()
		if probeErr == nil {
			return nil
		}
		return fmt.Errorf("mygo: secrets: %w", probeErr)
	})
	s, err := newShell(t.Context(), Options{
		Workspaces:  []session.Workspace{{ID: "星禾"}},
		Runner:      session.ScriptedRunner{},
		Env:         isolatedEnv(t),
		Credentials: book,
	})
	if err != nil {
		t.Fatal(err)
	}
	tt := mygoui.NewTester(s.view, 1080, 1400)
	waitText(t, tt, "环境有缺项，打开设置")
	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	waitText(t, tt, "ErrUnsupported")
	mu.Lock()
	probeErr = nil
	mu.Unlock()
	if err := tt.Click("重新检测"); err != nil {
		t.Fatal(err)
	}
	waitText(t, tt, "系统凭据库这次可以访问")
	if tt.HasText("ErrUnsupported") {
		t.Fatal("重新检测后仍显示不可用")
	}
	clickText(t, tt, "API Key")
	tt.Type("lkc2-redetect-0123456789ab")
	clickText(t, tt, "保存到本次运行")
	tt.Frame()
	tt.Frame()
	waitText(t, tt, "当前生效："+labelSourceMemory)
	if strings.Contains(strings.Join(tt.Texts(), "\n"), "lkc2-redetect-0123456789ab") {
		t.Fatal("重新检测后的界面出现了 Key")
	}
	if book.Status().Available != true {
		t.Fatal("重新检测没有把凭据库标成可用")
	}
}

func clearKeyEnv(t *testing.T) {
	t.Helper()
	t.Setenv(llm.EnvAPIKey, "")
	t.Setenv(llm.EnvAPIKeyAlias, "")
}

func unsupportedBook() *CredentialBook {
	book := NewCredentialBook(func() error {
		return fmt.Errorf("mygo: secrets: %w", errors.ErrUnsupported)
	})
	book.noteProbe(false, fmt.Errorf("mygo: secrets: %w", errors.ErrUnsupported))
	return book
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

type upstream struct {
	url        string
	blockFirst func()
	mu         sync.Mutex
	auths      []string
	rawBodies  [][]byte
	uas        []string
	paths      []string
	reply      func(n int) (content, tool, args, id string)
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	up := &upstream{reply: func(int) (string, string, string, string) {
		return "凭据已到达模型", "", "", ""
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		up.mu.Lock()
		n := len(up.auths)
		up.auths = append(up.auths, r.Header.Get("Authorization"))
		up.rawBodies = append(up.rawBodies, body)
		up.uas = append(up.uas, r.Header.Get("User-Agent"))
		up.paths = append(up.paths, r.URL.Path)
		block := up.blockFirst
		up.mu.Unlock()
		if n == 0 && block != nil {
			block()
		}
		content, tool, args, id := up.reply(n)
		writeChat(w, content, tool, args, id)
	}))
	t.Cleanup(srv.Close)
	up.url = srv.URL
	return up
}

func (u *upstream) replyTool(name, args, id string) {
	u.reply = func(n int) (string, string, string, string) {
		if n == 0 {
			return "", name, args, id
		}
		return "凭据已到达模型", "", "", ""
	}
}

func (u *upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.auths)
}

func (u *upstream) authAt(i int) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if i < 0 || i >= len(u.auths) {
		return ""
	}
	return u.auths[i]
}

func (u *upstream) bodies() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([][]byte, len(u.rawBodies))
	copy(out, u.rawBodies)
	return out
}

func (u *upstream) assertAllBearer(t *testing.T, key string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.auths) == 0 {
		t.Fatal("没有请求")
	}
	for _, got := range u.auths {
		if got != "Bearer "+key {
			t.Fatalf("Authorization 长度 %d，期望 %d", len(got), len("Bearer "+key))
		}
	}
}

func (u *upstream) assertGrok(t *testing.T, key string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	for i, path := range u.paths {
		if path != "/chat/completions" || u.uas[i] != "lantern/0.3 core/llm" {
			t.Fatalf("path=%s ua=%s", path, u.uas[i])
		}
		var wire map[string]any
		if err := json.Unmarshal(u.rawBodies[i], &wire); err != nil {
			t.Fatal(err)
		}
		if wire["model"] != "grok-4.6" {
			t.Fatalf("model=%v", wire["model"])
		}
		if bytes.Contains(u.rawBodies[i], []byte(key)) {
			t.Fatal("请求正文含有 Key")
		}
	}
}

func writeChat(w http.ResponseWriter, content, tool, args, id string) {
	msg := map[string]any{"role": "assistant"}
	finish := "stop"
	if tool != "" {
		msg["content"] = nil
		msg["tool_calls"] = []any{map[string]any{
			"id": id, "type": "function",
			"function": map[string]any{"name": tool, "arguments": args},
		}}
		finish = "tool_calls"
	} else {
		msg["content"] = content
	}
	body, _ := json.Marshal(map[string]any{
		"id": "c1", "model": "grok-4.6",
		"choices": []any{map[string]any{
			"index": 0, "message": msg, "finish_reason": finish,
		}},
		"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func newCredRunner(t *testing.T, book *CredentialBook, base string) (*session.LoopRunner, *session.CountTool, *session.Waiter, string) {
	t.Helper()
	root := t.TempDir()
	h, err := workspace.Create(t.Context(), root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	tool := session.NewExportCounter()
	waiter := session.NewWaiter()
	lr := &session.LoopRunner{
		Root:        root,
		Waiter:      waiter,
		Tool:        tool,
		NewProvider: (GrokFactory{Book: book, BaseURL: base}).New,
	}
	return lr, tool, waiter, root
}

type credAsk struct {
	result session.AskResult
	err    error
}

func runCredAsk(t *testing.T, lr *session.LoopRunner, waiter *session.Waiter, runID, prompt string, approve bool) (session.AskResult, error) {
	t.Helper()
	return runCredAskWait(t, lr, waiter, runID, prompt, approve, 10*time.Second)
}

func runCredAskWait(t *testing.T, lr *session.LoopRunner, waiter *session.Waiter, runID, prompt string, approve bool, wait time.Duration) (session.AskResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ch := make(chan credAsk, 1)
	go func() {
		stream := events.NewStream(8)
		go func() {
			for range stream.Events() {
			}
		}()
		res, err := lr.Ask(ctx, session.Ask{
			RunID: runID, WorkspaceID: "星禾", Prompt: prompt, Events: stream,
		})
		stream.Close()
		ch <- credAsk{res, err}
	}()
	if approve {
		if waiter == nil {
			t.Fatal("没有确认等待器")
		}
		deadline := time.Now().Add(5 * time.Second)
		var tk approval.Ticket
		for time.Now().Before(deadline) {
			if got, ok := waiter.Current(runID); ok {
				tk = got
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if tk.ID == "" {
			t.Fatal("没有等到确认单")
		}
		if err := waiter.Deliver(tk.ID, approval.Decision{Action: approval.ActionApprove}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case got := <-ch:
		return got.result, got.err
	case <-time.After(wait):
		return session.AskResult{}, fmt.Errorf("提问没有在 %s 内返回", wait)
	}
}

func snapshotFiles(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b.WriteString(path)
		b.WriteByte('\n')
		b.WriteString(info.ModTime().UTC().Format(time.RFC3339Nano))
		b.WriteByte(' ')
		b.WriteString(strings.TrimSpace(strings.ReplaceAll(info.Name(), "\n", "")))
		b.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func assertNoSecret(t *testing.T, root, secret string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(body, []byte(secret)) {
			t.Errorf("文件含有 Key：%s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func clickText(t *testing.T, tt *mygoui.Tester, label string) {
	t.Helper()
	var last error
	for i := 0; i < 10; i++ {
		tt.Frame()
		if err := tt.Click(label); err == nil {
			return
		} else {
			last = err
		}
		tt.Scroll(540, 420, 0, -280)
	}
	t.Fatalf("点不到 %s：%v", label, last)
}
