package envcheck

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/agent"
	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/audit"
	"github.com/loveRyujin/lantern/core/errcode"
	"github.com/loveRyujin/lantern/core/events"
	"github.com/loveRyujin/lantern/core/llm"
	"github.com/loveRyujin/lantern/core/policy"
	"github.com/loveRyujin/lantern/core/pyrt"
	"github.com/loveRyujin/lantern/core/pythonx"
	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/tools"
	"github.com/loveRyujin/lantern/core/workspace"
)

// 真实 agent.Loop 配生产 search_docs / run_python。模型只负责点名工具。
// 设置页指引必须含循环交回的同一句，并且错误码一致。
func TestLoopGuidanceMatchesSettings(t *testing.T) {
	url := closedLoopback(t)
	root := t.TempDir()
	py := filepathMissing(t)
	cfg := Config{OllamaBaseURL: url, OllamaTimeout: time.Second, PyrtRoot: root, Python: py}
	report, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	ws := openWorkspace(t)
	defer ws.Close()
	emb, err := rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(url))
	if err != nil {
		t.Fatal(err)
	}
	store, err := rag.NewSQLiteStore(t.Context(), ws.KB, rag.IdentityOf(emb))
	if err != nil {
		t.Fatal(err)
	}
	search, err := rag.NewSearchTool(emb, store)
	if err != nil {
		t.Fatal(err)
	}
	feedback := runLoop(t, ws, search, llm.ToolCall{
		ID: "s1", Name: "search_docs", Arguments: `{"query":"口径"}`,
	})
	if !strings.Contains(feedback, string(errcode.EmbeddingUnavailable)) || !strings.Contains(feedback, report.Ollama.Guidance) {
		t.Fatalf("循环输出和设置页不一致\npage=%s\nloop=%s", report.Ollama.Guidance, feedback)
	}
	if report.Ollama.Code != string(errcode.EmbeddingUnavailable) {
		t.Fatalf("code=%s", report.Ollama.Code)
	}

	sess, err := pythonx.New(t.Context(), pythonx.Config{Workspace: ws, RunID: "run-env", Runtime: pyrt.Runtime{}})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	pyFeedback := runLoop(t, ws, sess.PythonTool(), llm.ToolCall{
		ID: "p1", Name: "run_python", Arguments: `{"code":"print(1)"}`,
	})
	if !strings.Contains(pyFeedback, "runtime_unavailable") || !strings.Contains(pyFeedback, pythonRuntimeGuidance) {
		t.Fatalf("run_python=%s", pyFeedback)
	}
	if !strings.Contains(report.Python.Guidance, pythonRuntimeGuidance) || report.Python.Code != string(errcode.RuntimeUnavailable) {
		t.Fatalf("python finding=%+v", report.Python)
	}
	if report.Sandbox.Status != StatusBlocked {
		t.Fatalf("sandbox=%+v", report.Sandbox)
	}
}

func TestSearchDimensionGuidanceMatchesTool(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[[1,0,0]]}`))
	}))
	defer srv.Close()
	report, err := Check(context.Background(), Config{
		OllamaBaseURL: srv.URL,
		OllamaTimeout: time.Second,
		PyrtRoot:      t.TempDir(),
		Python:        filepathMissing(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	ws := openWorkspace(t)
	defer ws.Close()
	emb, err := rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	store, err := rag.NewSQLiteStore(t.Context(), ws.KB, rag.IdentityOf(emb))
	if err != nil {
		t.Fatal(err)
	}
	tool, err := rag.NewSearchTool(emb, store)
	if err != nil {
		t.Fatal(err)
	}
	_, execErr := tool.Execute(t.Context(), tools.Call{ID: "s1", Name: "search_docs", Args: []byte(`{"query":"口径"}`), WorkspaceID: ws.ID, RunID: "dim"})
	var te *tools.Error
	if !errors.As(execErr, &te) || !strings.Contains(report.Ollama.Guidance, te.Message) || !strings.Contains(report.Ollama.Guidance, "维度") {
		t.Fatalf("tool=%v page=%s", execErr, report.Ollama.Guidance)
	}
}

func filepathMissing(t *testing.T) string {
	t.Helper()
	return t.TempDir() + "/missing-python"
}

func openWorkspace(t *testing.T) *workspace.Handle {
	t.Helper()
	ws, err := workspace.Create(t.Context(), t.TempDir(), "星禾")
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func runLoop(t *testing.T, ws *workspace.Handle, tool tools.Tool, call llm.ToolCall) string {
	t.Helper()
	reg := &tools.Registry{}
	if err := reg.Register(tool); err != nil {
		t.Fatal(err)
	}
	rec := &recordingProvider{inner: llm.NewMock(llm.MustNewScript(
		llm.CallTools(call),
		llm.Say("结束"),
	))}
	loop := &agent.Loop{
		Provider: rec,
		Tools:    reg,
		Policy:   policy.Default(),
		Approver: &approval.Fake{},
		Tickets:  idleTickets{},
		Events:   &events.Recorder{},
		Log:      &agent.MemoryLog{},
		Audit:    &audit.Memory{},
		Config:   agent.Config{StepTimeout: 5 * time.Second, TotalTimeout: 15 * time.Second},
	}
	out, err := loop.Run(t.Context(), agent.Input{RunID: "run-env", WorkspaceID: ws.ID, Prompt: "看一下环境"})
	if rec.n() < 2 {
		t.Fatalf("模型没有看到工具结果 outcome=%+v err=%v reqs=%d", out, err, rec.n())
	}
	return requestText(rec.requests()[1])
}

func requestText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Content)
		b.WriteByte('\n')
	}
	return b.String()
}

type recordingProvider struct {
	inner llm.Provider
	mu    sync.Mutex
	reqs  []llm.Request
}

func (p *recordingProvider) ID() string { return "record" }

func (p *recordingProvider) Chat(ctx context.Context, req llm.Request) (llm.Response, error) {
	p.mu.Lock()
	copied := req
	copied.Messages = append([]llm.Message(nil), req.Messages...)
	p.reqs = append(p.reqs, copied)
	p.mu.Unlock()
	return p.inner.Chat(ctx, req)
}

func (p *recordingProvider) n() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reqs)
}

func (p *recordingProvider) requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.reqs...)
}

type idleTickets struct{}

func (idleTickets) Create(context.Context, approval.Ticket) error { return nil }
func (idleTickets) Decide(context.Context, string, approval.Decision) (approval.DecideResult, error) {
	return approval.DecideResult{}, errors.New("envcheck: 这次循环不该确认")
}
func (idleTickets) Consume(context.Context, string, approval.ConsumeContext) error {
	return errors.New("envcheck: 这次循环不该消费确认单")
}
