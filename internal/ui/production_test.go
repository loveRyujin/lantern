package ui

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"github.com/loveRyujin/lantern/core/agent"
	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/llm"
	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/run"
	"github.com/loveRyujin/lantern/core/tools"
	"github.com/loveRyujin/lantern/core/workspace"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

const (
	xingheMarker = "星禾独有口径XH-MARKER-7f3a"
	yunsanMarker = "云杉独有口径YS-MARKER-91c2"
	xinghePhone  = "13800007001"
	yunsanPhone  = "13900007002"
	prodKey      = "lk-w7g-0123456789abcdef"
)

func TestProductionModeUsesGrokWhenKeyExists(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	tt := d.tt
	tt.Frame()
	if !tt.HasText("生产：grok。工具是 search_docs、run_sql、run_python、export_data。") {
		t.Fatalf("没有标明生产模式：%q", tt.Texts())
	}
	if d.lr.Demo || d.lr.Production == nil {
		t.Fatalf("demo=%v production=%v", d.lr.Demo, d.lr.Production != nil)
	}
	d.up.reply = func(n int) (string, string, string, string) {
		if n == 0 {
			return "", "run_sql", mustJSON(t, map[string]string{"sql": prodSQL}), "sql-1"
		}
		return "星禾 8 月和 9 月的已支付金额见图。", "", "", ""
	}
	ask(t, tt, "华东已支付金额")
	tt.Frame()
	assertProductionAssembly(t, d.lr)
	rc, ok := d.s.analysis.Charts("星禾", lastAssistant(t, d.s).RunID)
	if !ok || len(rc.Tables) != 1 || rc.Tables[0].Series == nil {
		t.Fatalf("没有来自本次 run_sql 的结构化图表：%+v", rc)
	}
	series := rc.Tables[0].Series
	if series.Labels[0] != "2026-08" || series.Labels[1] != "2026-09" || series.Values[0] != 10000 || series.Values[1] != 13000 {
		t.Fatalf("图表不是本库结果：%+v", series)
	}
	if !tt.HasText("paid_cents 按 month · run_sql sql-1") {
		t.Fatalf("界面没有画出本次 SQL 图表：%q", tt.Texts())
	}
	if strings.Contains(strings.Join(tt.Texts(), "\n"), yunsanMarker) || seriesContains(series, 7) {
		t.Fatal("星禾的图表混入了云杉的数")
	}
}

func TestNoKeyStaysDemoUntilSaveThenProduction(t *testing.T) {
	clearKeyEnv(t)
	book := unsupportedBook()
	root := prodRoot(t)
	up := newUpstream(t)
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: book, GrokBaseURL: up.url, Embedder: prodEmbedder(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.analysis.Close() })
	tt := mygoui.NewTester(s.view, 1080, 1600)
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "演示：确定性模型") || !strings.Contains(joined, "请到设置页配置") {
		t.Fatalf("没有提示去设置页：%s", joined)
	}
	if lr, _ := s.runner.(*session.LoopRunner); lr == nil || !lr.Demo || lr.Production != nil {
		t.Fatal("没有 Key 时不应进入生产 Runner")
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	clickText(t, tt, "API Key")
	tt.Type(prodKey)
	clickText(t, tt, "保存到本次运行")
	tt.Frame()
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("生产：grok。工具是 search_docs、run_sql、run_python、export_data。") {
		t.Fatalf("保存后仍不是生产模式：%q", tt.Texts())
	}
	up.reply = func(int) (string, string, string, string) { return "生产回答到了。", "", "", "" }
	ask(t, tt, "现在有 Key 了")
	waitText(t, tt, "生产回答到了。")
	up.assertAllBearer(t, prodKey)
	assertProductionAssembly(t, s.runner.(*session.LoopRunner))

	if err := tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	clickText(t, tt, "清除内存中的 Key")
	tt.Frame()
	if err := tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	before := up.calls()
	ask(t, tt, "Key 已经删了")
	waitText(t, tt, "missing_api_key")
	waitText(t, tt, llm.MissingAPIKeyMessage)
	if up.calls() != before {
		t.Fatalf("缺 Key 仍打到了上游，或悄悄换成了演示模型：calls %d -> %d", before, up.calls())
	}
	if lr := s.runner.(*session.LoopRunner); lr.Demo || lr.Production == nil {
		t.Fatal("删除 Key 后回到了演示模型")
	}
}

func TestCheckPromptStaysDemoEvenWithKey(t *testing.T) {
	clearKeyEnv(t)
	book := unsupportedBook()
	if err := book.Save(prodKey); err != nil {
		t.Fatal(err)
	}
	root := prodRoot(t)
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}},
		CheckPrompt: "上个月营收是多少", Credentials: book, Env: isolatedEnv(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	lr, ok := s.runner.(*session.LoopRunner)
	if !ok || !lr.Demo || lr.Production != nil || session.ProductionKind(lr.Tool) != "count" {
		t.Fatalf("冒烟窗口不应切到生产 Runner：demo=%v kind=%s", ok && lr.Demo, session.ProductionKind(lr.Tool))
	}
}

func TestProductionSearchCitesThisRun(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	id := chunkByText(t, d.root, "星禾", xingheMarker)
	d.up.reply = func(n int) (string, string, string, string) {
		if n == 0 {
			return "", "search_docs", mustJSON(t, map[string]string{"query": xingheMarker}), "search-1"
		}
		return "口径见 [[cite:" + id + "]]。", "", "", ""
	}
	ask(t, d.tt, "星禾的 GMV 口径是什么")
	d.tt.Frame()
	msg := lastAssistant(t, d.s)
	if msg.Status != "completed" || !strings.Contains(msg.Text, "[[cite:"+id+"]]") {
		t.Fatalf("引用没有通过或没有用本次检索的 chunk：%+v", msg)
	}
	body := bytes.Join(d.up.bodies(), nil)
	if !bytes.Contains(body, []byte(id)) || !bytes.Contains(body, []byte(xingheMarker)) {
		t.Fatal("模型没有收到本次 search_docs 的片段")
	}
	if bytes.Contains(body, []byte(yunsanMarker)) {
		t.Fatal("星禾的检索结果含有云杉口径")
	}
	assertProductionAssembly(t, d.lr)
}

func TestProductionMissingDependencyDoesNotDisableOthers(t *testing.T) {
	clearKeyEnv(t)
	book := unsupportedBook()
	if err := book.Save(prodKey); err != nil {
		t.Fatal(err)
	}
	root := prodRoot(t)
	seedPaid(t, root, "星禾", []paidRow{{"2026-08", 10000, "xh-u1"}, {"2026-09", 13000, "xh-u2"}})
	up := newUpstream(t)
	down := closedOllama(t)
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: book, GrokBaseURL: up.url, Embedder: down,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.analysis.Close() })
	lr := s.runner.(*session.LoopRunner)
	lr.Config = agent.Config{MaxSteps: 6, StepTimeout: 20 * time.Second, TotalTimeout: time.Minute}
	tt := tester(s)
	up.reply = func(n int) (string, string, string, string) {
		switch n {
		case 0:
			return "", "search_docs", mustJSON(t, map[string]string{"query": xingheMarker}), "search-down"
		case 1:
			return "", "run_python", mustJSON(t, map[string]string{"code": "print(1)\n"}), "py-down"
		case 2:
			return "", "run_sql", mustJSON(t, map[string]string{"sql": prodSQL}), "sql-down"
		default:
			return "检索和 Python 不可用，SQL 结果仍在。", "", "", ""
		}
	}
	ask(t, tt, "依赖缺了还能查数吗")
	tt.Frame()
	msg := lastAssistant(t, s)
	if msg.Status != "completed" {
		t.Fatalf("其他工具被缺依赖拖垮了：%+v", msg)
	}
	blob := eventBlob(t, root, "星禾", msg.RunID)
	modelSaw := bytes.Join(up.bodies(), nil)
	if !bytes.Contains(blob, []byte("embedding_unavailable")) || !bytes.Contains(modelSaw, []byte("无法连接本机 Ollama")) {
		t.Fatalf("search_docs 没有把嵌入不可用指引交回模型：events=%s", blob)
	}
	if !bytes.Contains(blob, []byte("runtime_unavailable")) || !bytes.Contains(modelSaw, []byte("Python 环境不可用，请先显式准备运行环境")) {
		t.Fatalf("run_python 没有返回运行时不可用：events=%s", blob)
	}
	rc, ok := s.analysis.Charts("星禾", msg.RunID)
	if !ok || len(rc.Tables) != 1 || rc.Tables[0].Series == nil || len(rc.Failures) != 1 {
		t.Fatalf("失败记录和 SQL 图表不一致：%+v", rc)
	}
	if rc.Failures[0].Code != "runtime_unavailable" || len(rc.Charts) != 0 {
		t.Fatalf("Python 失败却留下了图表：%+v", rc)
	}
	assertProductionAssembly(t, lr)
}

func TestProductionExportRejectAndForgeryDoNotOpen(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, false)
	d.up.reply = func(n int) (string, string, string, string) {
		if n == 0 {
			return "", "export_data", prodExportArgs(t), "export-1"
		}
		return "没有导出。", "", "", ""
	}
	deliverNext(t, d.s, approval.ActionReject)
	ask(t, d.tt, "把联系人导出来")
	d.tt.Frame()
	if d.export().Opens() != 0 {
		t.Fatalf("拒绝后打开了敏感库 %d 次", d.export().Opens())
	}
	if n := len(csvFiles(t, d.root, "星禾")); n != 0 {
		t.Fatalf("拒绝后生成了 %d 个文件", n)
	}
	assertSensitiveAbsentPath(t, filepath.Join(d.root, "workspaces", "星禾"))
	msg := lastAssistant(t, d.s)
	if msg.Status != run.StateRejected {
		t.Fatalf("状态=%s", msg.Status)
	}

	tool := d.export()
	_, err := tool.Execute(t.Context(), tools.Call{
		Name: "export_data", ApprovalID: "forged-ticket", WorkspaceID: "星禾",
		RunID: "run-forged", StepID: "step-forged", Args: []byte(prodExportArgs(t)),
	})
	if err == nil || !strings.Contains(err.Error(), "export_unconfirmed") {
		t.Fatalf("伪造确认单 err=%v", err)
	}
	if tool.Opens() != 0 {
		t.Fatalf("伪造确认单打开了敏感库 %d 次", tool.Opens())
	}
	assertSensitiveAbsentPath(t, filepath.Join(d.root, "workspaces", "星禾"))
}

func TestProductionExportApproveOnceAndResume(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	seedContacts(t, d.root, "星禾", "u-xh", xinghePhone, "xh@example.com")
	seedContacts(t, d.root, "云杉", "u-ys", yunsanPhone, "ys@example.com")
	d.up.reply = func(n int) (string, string, string, string) {
		if n == 0 {
			return "", "export_data", prodExportArgs(t), "export-ok"
		}
		return "导出已完成，明细不在这句回答里。", "", "", ""
	}
	deliverNext(t, d.s, approval.ActionApprove)
	ask(t, d.tt, "导出星禾联系人")
	d.tt.Frame()
	msg := lastAssistant(t, d.s)
	if msg.Status != run.StateCompleted {
		t.Fatalf("导出没有完成：%+v note=%s", msg, msg.Note)
	}
	if d.export().Opens() != 1 {
		t.Fatalf("打开次数=%d", d.export().Opens())
	}
	files := csvFiles(t, d.root, "星禾")
	if len(files) != 1 {
		t.Fatalf("导出文件=%v", files)
	}
	fileBody, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSuffix(filepath.Base(files[0]), ".csv")
	if !bytes.Contains(fileBody, []byte("# idempotency_key="+key)) || !bytes.Contains(fileBody, []byte(xinghePhone)) {
		t.Fatalf("文件缺少幂等键或数据：%s", fileBody)
	}
	if bytes.Contains(fileBody, []byte(yunsanPhone)) {
		t.Fatal("星禾的导出文件含有云杉的手机号")
	}
	modelSaw := bytes.Join(d.up.bodies(), nil)
	if bytes.Contains(modelSaw, []byte(xinghePhone)) || bytes.Contains(modelSaw, []byte(yunsanPhone)) || bytes.Contains(modelSaw, []byte("xh@example.com")) {
		t.Fatal("交给模型的内容含有敏感明文")
	}
	if !bytes.Contains(modelSaw, []byte("idempotency_key")) || !bytes.Contains(modelSaw, []byte(key)) || !bytes.Contains(modelSaw, []byte("rows")) {
		t.Fatal("模型没有拿到行数、文件名和幂等键")
	}
	runsPath := filepath.Join(d.root, "workspaces", "星禾", "runs.db")
	runsBody, err := os.ReadFile(runsPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(runsBody, []byte(xinghePhone)) {
		t.Fatal("runs.db 含有手机号")
	}
	if n := len(csvFiles(t, d.root, "云杉")); n != 0 {
		t.Fatalf("云杉生成了 %d 个导出文件", n)
	}

	d.tt.Frame()
	d.s.reloadList()
	if len(shellList(d.s)) != 0 {
		t.Fatal("批准后的确认单还在待确认列表")
	}

	restarted := restartProd(t, d.root, d.book, d.up.url, d.emb)
	restarted.tt.Frame()
	restarted.s.reloadList()
	if len(shellList(restarted.s)) != 0 {
		t.Fatalf("重启后仍有待确认：%+v", shellList(restarted.s))
	}
	if n := len(csvFiles(t, d.root, "星禾")); n != 1 {
		t.Fatalf("重启后文件数=%d", n)
	}
	if restarted.export().Opens() != 0 {
		t.Fatalf("重启后又打开了敏感库 %d 次", restarted.export().Opens())
	}
}

func TestProductionExportDeferThenResumeWritesOneFile(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	seedContacts(t, d.root, "星禾", "u-xh", xinghePhone, "xh@example.com")
	d.up.replyTool("export_data", prodExportArgs(t), "export-defer")
	deliverNext(t, d.s, approval.ActionDefer)
	ask(t, d.tt, "先导出，我再决定")
	d.tt.Frame()
	if d.export().Opens() != 0 || len(csvFiles(t, d.root, "星禾")) != 0 {
		t.Fatalf("暂缓打开=%d 文件=%v", d.export().Opens(), csvFiles(t, d.root, "星禾"))
	}
	d.s.reloadList()
	list := shellList(d.s)
	if len(list) != 1 {
		t.Fatalf("待确认=%+v", list)
	}
	ticket := list[0]

	restarted := restartProd(t, d.root, d.book, d.up.url, d.emb)
	tt := restarted.tt
	tt.Frame()
	restarted.s.reloadList()
	tt.Frame()
	if err := tt.Click("重开 " + ticket.ID); err != nil {
		t.Fatalf("重开：%v texts=%q", err, tt.Texts())
	}
	waitText(t, tt, "批准")
	if err := tt.Click("批准"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if len(csvFiles(t, d.root, "星禾")) == 1 && !restarted.s.waiter.Busy(ticket.RunID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	files := csvFiles(t, d.root, "星禾")
	if len(files) != 1 {
		t.Fatalf("Resume 后文件=%v notice=%s", files, shellNotice(restarted.s))
	}
	if restarted.export().Opens() != 1 {
		t.Fatalf("Resume 打开次数=%d", restarted.export().Opens())
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(xinghePhone)) || !bytes.Contains(body, []byte("# idempotency_key=")) {
		t.Fatalf("Resume 写出的文件不对：%s", body)
	}
	if st := runState(t, d.root, "星禾", ticket.RunID); st != run.StateCompleted {
		t.Fatalf("Resume 后状态=%s", st)
	}

	again := restartProd(t, d.root, d.book, d.up.url, d.emb)
	again.s.reopen(ticket)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		again.tt.Frame()
		if strings.Contains(shellNotice(again.s), "awaiting_approval") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(shellNotice(again.s), "awaiting_approval") {
		t.Fatalf("再次重开没有停在已完成的运行上：%s", shellNotice(again.s))
	}
	if n := len(csvFiles(t, d.root, "星禾")); n != 1 {
		t.Fatalf("再次重启后文件数=%d", n)
	}
	if again.export().Opens() != 0 {
		t.Fatalf("再次重开打开了敏感库 %d 次", again.export().Opens())
	}
}

type prodDesk struct {
	s    *shell
	tt   *mygoui.Tester
	up   *upstream
	lr   *session.LoopRunner
	root string
	book *CredentialBook
	emb  rag.Embedder
}

func newProdDesk(t *testing.T, key string, withData bool) prodDesk {
	t.Helper()
	book := unsupportedBook()
	if key != "" {
		if err := book.Save(key); err != nil {
			t.Fatal(err)
		}
	}
	root := prodRoot(t)
	if withData {
		seedMetric(t, root, "星禾", xingheMarker)
		seedMetric(t, root, "云杉", yunsanMarker)
		seedPaid(t, root, "星禾", []paidRow{{"2026-08", 10000, "xh-u1"}, {"2026-09", 13000, "xh-u2"}})
		seedPaid(t, root, "云杉", []paidRow{{"2026-08", 7, "ys-u1"}})
	}
	up := newUpstream(t)
	emb := prodEmbedder(t)
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: book, GrokBaseURL: up.url, Embedder: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.analysis.Close() })
	lr := s.runner.(*session.LoopRunner)
	lr.Config = agent.Config{MaxSteps: 6, StepTimeout: 20 * time.Second, TotalTimeout: time.Minute}
	return prodDesk{s: s, tt: tester(s), up: up, lr: lr, root: root, book: book, emb: emb}
}

func restartProd(t *testing.T, root string, book *CredentialBook, base string, emb rag.Embedder) prodDesk {
	t.Helper()
	up := newUpstream(t)
	up.url = base
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: book, GrokBaseURL: base, Embedder: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.analysis.Close() })
	lr := s.runner.(*session.LoopRunner)
	lr.Config = agent.Config{MaxSteps: 4, StepTimeout: 20 * time.Second, TotalTimeout: time.Minute}
	return prodDesk{s: s, tt: tester(s), up: up, lr: lr, root: root, book: book, emb: emb}
}

func (d prodDesk) export() *session.ExportTool {
	return d.lr.Production.Export
}

func prodRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, id := range []string{"星禾", "云杉"} {
		h, err := workspace.Create(t.Context(), root, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func prodEmbedder(t *testing.T) rag.Embedder {
	t.Helper()
	emb, err := rag.NewFakeEmbedder("fake:deterministic", 8)
	if err != nil {
		t.Fatal(err)
	}
	return emb
}

func closedOllama(t *testing.T) rag.Embedder {
	t.Helper()
	env := isolatedEnv(t)
	emb, err := rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(env.OllamaBaseURL))
	if err != nil {
		t.Fatal(err)
	}
	return emb
}

const prodSQL = "SELECT substr(created_at,1,7) AS month, SUM(amount_cents) AS paid_cents FROM orders WHERE status='已支付' GROUP BY month ORDER BY month"

type paidRow struct {
	month string
	cents int
	user  string
}

func seedPaid(t *testing.T, root, id string, rows []paidRow) {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, row := range rows {
		if _, err := h.Analytics.ExecContext(t.Context(),
			`INSERT INTO users (id, display_name, city) VALUES (?, ?, '上海')`, row.user, row.user); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Analytics.ExecContext(t.Context(),
			`INSERT INTO orders (id, user_id, created_at, status, amount_cents) VALUES (?, ?, ?, '已支付', ?)`,
			"ord-"+row.user, row.user, row.month+"-15T00:00:00Z", row.cents); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Analytics.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

func seedMetric(t *testing.T, root, id, marker string) {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	body := "# 手册\n\n引言\n\n## GMV\n\n" + marker + "\n"
	docPath := filepath.Join(t.TempDir(), "手册.md")
	if err := os.WriteFile(docPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rag.ImportFile(t.Context(), h.KB, prodEmbedder(t), docPath, "metric-handbook", rag.WithStrategy(rag.StrategyStructural)); err != nil {
		t.Fatal(err)
	}
}

func seedContacts(t *testing.T, root, id, user, phone, email string) {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	approvalID := "seed-" + user
	insertExportApproval(t, h, approvalID)
	cc := approval.ConsumeContext{RunID: "run-" + approvalID, StepID: "step", ArgsHash: seedHash(t)}
	grant, err := h.ConfirmExport(t.Context(), approvalID, cc, "user_contacts")
	if err != nil {
		t.Fatal(err)
	}
	db, err := h.OpenSensitive(t.Context(), grant)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO user_contacts (user_id, phone, email) VALUES (?, ?, ?)`, user, phone, email); err != nil {
		t.Fatal(err)
	}
}

func insertExportApproval(t *testing.T, h *workspace.Handle, id string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	hash := seedHash(t)
	if _, err := h.Runs.ExecContext(t.Context(),
		`INSERT INTO runs (id, state, version, context, created_at, updated_at) VALUES (?, 'completed', 0, '', ?, ?)`,
		"run-"+id, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Runs.ExecContext(t.Context(), `
		INSERT INTO approvals (
			id, run_id, step_id, params_hash, params_json, decision, created_at, decided_at,
			workspace_id, action, export_object, expires_at, state, version
		) VALUES (?, ?, 'step', ?, '{}', 'approve', ?, ?, ?, 'export_data', 'user_contacts', ?, 'approved', 1)`,
		id, "run-"+id, hash, now, now, h.ID, time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

func seedHash(t *testing.T) string {
	t.Helper()
	sum, err := approval.ParamsHash([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func chunkByText(t *testing.T, root, id, text string) string {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var chunkID string
	if err := h.KB.QueryRowContext(t.Context(), `SELECT id FROM chunks WHERE text = ?`, text).Scan(&chunkID); err != nil {
		t.Fatal(err)
	}
	return chunkID
}

func prodExportArgs(t *testing.T) string {
	t.Helper()
	return mustJSON(t, map[string]any{"object": "user_contacts", "fields": []string{"phone", "email"}})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func assertProductionAssembly(t *testing.T, lr *session.LoopRunner) {
	t.Helper()
	asm := lr.Assembly()
	g, ok := asm.Provider.(*llm.Grok)
	if !ok || !strings.HasPrefix(g.ID(), "grok:") {
		t.Fatalf("provider=%T id=%v", asm.Provider, providerID(asm.Provider))
	}
	if len(asm.Tools) != 4 {
		t.Fatalf("注册了 %d 个工具", len(asm.Tools))
	}
	got := map[string]bool{}
	for _, tool := range asm.Tools {
		kind := session.ProductionKind(tool)
		if kind == "stub" || kind == "count" || kind == "other" || kind == "" {
			t.Fatalf("不是生产实现：%T %s", tool, kind)
		}
		got[kind] = true
	}
	for _, name := range []string{"search_docs", "run_sql", "run_python", "export_data"} {
		if !got[name] {
			t.Fatalf("缺少 %s，现有 %v", name, got)
		}
	}
}

func providerID(p llm.Provider) string {
	if p == nil {
		return ""
	}
	return p.ID()
}

func lastAssistant(t *testing.T, s *shell) session.Message {
	t.Helper()
	th := s.state.Thread(s.state.ActiveID())
	if th == nil {
		t.Fatal("没有会话")
	}
	for i := len(th.Messages) - 1; i >= 0; i-- {
		if th.Messages[i].Role != session.RoleUser {
			return th.Messages[i]
		}
	}
	t.Fatal("没有回答")
	return session.Message{}
}

func deliverNext(t *testing.T, s *shell, action approval.Action) {
	t.Helper()
	waiter := s.waiter
	shown := make(chan approval.Ticket, 2)
	waiter.SetOnShow(func(tk approval.Ticket) {
		s.showTicket(tk)
		shown <- tk
	})
	go func() {
		select {
		case tk := <-shown:
			_ = waiter.Deliver(tk.ID, approval.Decision{Action: action})
		case <-time.After(15 * time.Second):
		}
	}()
}

func csvFiles(t *testing.T, root, id string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "workspaces", id, "exports", "*.csv"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

func assertSensitiveAbsentPath(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"sensitive.db", "sensitive.db-wal", "sensitive.db-shm"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s 存在或无法确认：%v", name, err)
		}
	}
}

func eventBlob(t *testing.T, root, id, runID string) []byte {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	rows, err := h.Runs.QueryContext(t.Context(), `SELECT kind, payload FROM run_events WHERE run_id = ?`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var buf bytes.Buffer
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			t.Fatal(err)
		}
		buf.WriteString(kind)
		buf.WriteByte('\n')
		buf.WriteString(payload)
		buf.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func runState(t *testing.T, root, id, runID string) string {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var state string
	if err := h.Runs.QueryRowContext(t.Context(), `SELECT state FROM runs WHERE id = ?`, runID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func seriesContains(series *session.Series, want float64) bool {
	if series == nil {
		return false
	}
	for _, v := range series.Values {
		if v == want {
			return true
		}
	}
	return false
}
