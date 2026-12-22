package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/llm"
	"github.com/loveRyujin/lantern/core/pyrt"
	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/run"
	"github.com/loveRyujin/lantern/core/workspace"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

func TestDemoRestartDoesNotConsumeProductionExportThenRecovers(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	seedContacts(t, d.root, "星禾", "u-xh", xinghePhone, "xh@example.com")
	d.up.replyTool("export_data", prodExportArgs(t), "export-defer")
	deliverNext(t, d.s, approval.ActionDefer)
	ask(t, d.tt, "先导出，我再决定")
	d.tt.Frame()
	d.s.reloadList()
	list := shellList(d.s)
	if len(list) != 1 {
		t.Fatalf("待确认=%+v", list)
	}
	ticket := list[0]
	if !session.ProductionExportTicket(ticket) {
		t.Fatalf("生产暂缓单识别失败：%+v", ticket)
	}

	demo := restartDemo(t, d.root, d.up.url, d.emb)
	assertDemoBlocksProductionTicket(t, demo.s, demo.tt, ticket, d.root)

	if err := demo.tt.Click("设置"); err != nil {
		t.Fatal(err)
	}
	clickText(t, demo.tt, "API Key")
	demo.tt.Type(prodKey)
	clickText(t, demo.tt, "保存到本次运行")
	demo.tt.Frame()
	if err := demo.tt.Click("返回对话"); err != nil {
		t.Fatal(err)
	}
	demo.tt.Frame()
	if lr := demo.s.runner.(*session.LoopRunner); lr.Demo || lr.Production == nil {
		t.Fatal("设置页保存 Key 后没有切回生产 Runner")
	}
	approvePendingExport(t, demo.s, demo.tt, ticket, d.root)
}

func TestDemoRestartThenEnvKeyRestartApprovesSameTicket(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	seedContacts(t, d.root, "星禾", "u-xh", xinghePhone, "xh@example.com")
	d.up.replyTool("export_data", prodExportArgs(t), "export-defer-env")
	deliverNext(t, d.s, approval.ActionDefer)
	ask(t, d.tt, "先导出，我再决定")
	d.tt.Frame()
	d.s.reloadList()
	list := shellList(d.s)
	if len(list) != 1 {
		t.Fatalf("待确认=%+v", list)
	}
	ticket := list[0]

	demo := restartDemo(t, d.root, d.up.url, d.emb)
	assertDemoBlocksProductionTicket(t, demo.s, demo.tt, ticket, d.root)

	t.Setenv(llm.EnvAPIKey, prodKey)
	restarted := restartProd(t, d.root, unsupportedBook(), d.up.url, d.emb)
	approvePendingExport(t, restarted.s, restarted.tt, ticket, d.root)
}

func TestCheckAndChartDemoDoNotConsumeProductionExport(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	seedContacts(t, d.root, "星禾", "u-xh", xinghePhone, "xh@example.com")
	d.up.replyTool("export_data", prodExportArgs(t), "export-defer-check")
	deliverNext(t, d.s, approval.ActionDefer)
	ask(t, d.tt, "先导出，我再决定")
	d.tt.Frame()
	d.s.reloadList()
	list := shellList(d.s)
	if len(list) != 1 {
		t.Fatalf("待确认=%+v", list)
	}
	ticket := list[0]

	book := unsupportedBook()
	if err := book.Save(prodKey); err != nil {
		t.Fatal(err)
	}
	checkShell, err := newShell(t.Context(), Options{
		Root: d.root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		CheckPrompt: "上个月营收是多少", Credentials: book, Env: isolatedEnv(t),
		GrokBaseURL: d.up.url, Embedder: d.emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAnalysis(checkShell) })
	assertDemoBlocksProductionTicket(t, checkShell, tester(checkShell), ticket, d.root)

	chartShell, err := newShell(t.Context(), Options{
		Root: d.root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Python: &pyrt.Runtime{}, Credentials: book, Env: isolatedEnv(t),
		GrokBaseURL: d.up.url, Embedder: d.emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAnalysis(chartShell) })
	assertDemoBlocksProductionTicket(t, chartShell, tester(chartShell), ticket, d.root)
}

func TestProductionDoesNotConsumeLeftoverDemoTicket(t *testing.T) {
	clearKeyEnv(t)
	root := prodRoot(t)
	book := unsupportedBook()
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: book,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAnalysis(s) })
	if lr := s.runner.(*session.LoopRunner); !lr.Demo {
		t.Fatal("没有 Key 时应是演示模式")
	}
	tt := tester(s)
	tt.Frame()
	deliverNext(t, s, approval.ActionDefer)
	ask(t, tt, "演示导出")
	tt.Frame()
	s.reloadList()
	list := shellList(s)
	if len(list) != 1 {
		t.Fatalf("演示待确认=%+v", list)
	}
	ticket := list[0]
	if session.ProductionExportTicket(ticket) {
		t.Fatalf("演示单被识别成生产单：%+v", ticket)
	}

	if err := book.Save(prodKey); err != nil {
		t.Fatal(err)
	}
	up := newUpstream(t)
	prod, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: book, GrokBaseURL: up.url, Embedder: prodEmbedder(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAnalysis(prod) })
	if prod.runner.(*session.LoopRunner).Production == nil {
		t.Fatal("有 Key 重启没有进入生产模式")
	}
	pt := tester(prod)
	pt.Frame()
	prod.reloadList()
	pt.Frame()
	if err := pt.Click("重开 " + ticket.ID); err != nil {
		t.Fatalf("重开：%v texts=%q", err, pt.Texts())
	}
	waitConfirmDialog(t, pt)
	if err := pt.Click("批准"); err != nil {
		t.Fatal(err)
	}
	waitNotice(t, pt, prod, session.ProductionDemoExportNotice)
	if runState(t, root, "星禾", ticket.RunID) != run.StateAwaitingApproval {
		t.Fatalf("运行状态=%s", runState(t, root, "星禾", ticket.RunID))
	}
	if approvalState(t, root, "星禾", ticket.ID) != string(approval.StatePending) {
		t.Fatalf("确认单状态=%s", approvalState(t, root, "星禾", ticket.ID))
	}
	prod.reloadList()
	if left := shellList(prod); len(left) != 1 || left[0].ID != ticket.ID {
		t.Fatalf("演示单没有留在待确认列表：%+v", left)
	}
	if prod.runner.(*session.LoopRunner).Production.Export.Opens() != 0 {
		t.Fatal("生产模式打开了敏感库")
	}
	if n := len(csvFiles(t, root, "星禾")); n != 0 {
		t.Fatalf("生成了 %d 个 csv", n)
	}
}

func TestProductionExportSymlinkDoesNotComplete(t *testing.T) {
	clearKeyEnv(t)
	d := newProdDesk(t, prodKey, true)
	seedContacts(t, d.root, "星禾", "u-xh", xinghePhone, "xh@example.com")
	outside := t.TempDir()
	exports := filepath.Join(d.root, "workspaces", "星禾", "exports")
	if err := os.Remove(exports); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, exports); err != nil {
		t.Fatal(err)
	}
	d.up.replyTool("export_data", prodExportArgs(t), "export-link")
	deliverNext(t, d.s, approval.ActionApprove)
	ask(t, d.tt, "导出星禾联系人")
	d.tt.Frame()
	matches, _ := filepath.Glob(filepath.Join(outside, "*.csv"))
	if len(matches) != 0 {
		t.Fatalf("csv 写到了工作区外：%v", matches)
	}
	msg := lastAssistant(t, d.s)
	if msg.Status == run.StateCompleted {
		t.Fatalf("符号链接拦截后仍标成 completed：%+v", msg)
	}
	if st := runState(t, d.root, "星禾", msg.RunID); st == run.StateCompleted {
		t.Fatalf("符号链接拦截后运行状态=%s", st)
	}
	if d.export().Opens() != 0 {
		t.Fatalf("符号链接拦截后仍打开敏感库 %d 次", d.export().Opens())
	}
}

type demoDesk struct {
	s  *shell
	tt *mygoui.Tester
}

func restartDemo(t *testing.T, root, base string, emb rag.Embedder) demoDesk {
	t.Helper()
	s, err := newShell(t.Context(), Options{
		Root: root, Workspaces: []session.Workspace{{ID: "星禾"}, {ID: "云杉"}},
		Env: isolatedEnv(t), Credentials: unsupportedBook(), GrokBaseURL: base, Embedder: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAnalysis(s) })
	lr := s.runner.(*session.LoopRunner)
	if !lr.Demo || lr.Production != nil {
		t.Fatalf("无 Key 重启没有进入演示：demo=%v production=%v", lr.Demo, lr.Production != nil)
	}
	tt := mygoui.NewTester(s.view, 1080, 1600)
	tt.Frame()
	return demoDesk{s: s, tt: tt}
}

func assertDemoBlocksProductionTicket(t *testing.T, s *shell, tt *mygoui.Tester, ticket approval.Ticket, root string) {
	t.Helper()
	tt.Frame()
	s.reloadList()
	tt.Frame()
	if err := tt.Click("重开 " + ticket.ID); err != nil {
		t.Fatalf("重开：%v texts=%q", err, tt.Texts())
	}
	waitConfirmDialog(t, tt)
	if err := tt.Click("批准"); err != nil {
		t.Fatal(err)
	}
	waitNotice(t, tt, s, session.DemoProductionExportNotice)
	if !strings.Contains(shellNotice(s), "API Key") {
		t.Fatalf("提示没有引导配置 Key：%s", shellNotice(s))
	}
	if runState(t, root, "星禾", ticket.RunID) != run.StateAwaitingApproval {
		t.Fatalf("运行状态=%s", runState(t, root, "星禾", ticket.RunID))
	}
	if approvalState(t, root, "星禾", ticket.ID) != string(approval.StatePending) {
		t.Fatalf("确认单状态=%s", approvalState(t, root, "星禾", ticket.ID))
	}
	s.reloadList()
	if left := shellList(s); len(left) != 1 || left[0].ID != ticket.ID {
		t.Fatalf("确认单没有留在待确认列表：%+v", left)
	}
	if n := len(csvFiles(t, root, "星禾")); n != 0 {
		t.Fatalf("演示拦截后生成了 csv：%v", csvFiles(t, root, "星禾"))
	}
	if lr, ok := s.runner.(*session.LoopRunner); ok {
		if counter, ok := lr.Tool.(*session.CountTool); ok && counter.N() != 0 {
			t.Fatalf("演示 CountTool 执行了 %d 次", counter.N())
		}
	}
}

func approvePendingExport(t *testing.T, s *shell, tt *mygoui.Tester, ticket approval.Ticket, root string) {
	t.Helper()
	tt.Frame()
	s.reloadList()
	tt.Frame()
	if err := tt.Click("重开 " + ticket.ID); err != nil {
		t.Fatalf("重开：%v texts=%q notice=%s", err, tt.Texts(), shellNotice(s))
	}
	waitConfirmDialog(t, tt)
	if err := tt.Click("批准"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if len(csvFiles(t, root, "星禾")) == 1 && !s.waiter.Busy(ticket.RunID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	files := csvFiles(t, root, "星禾")
	if len(files) != 1 {
		t.Fatalf("恢复后文件=%v notice=%s", files, shellNotice(s))
	}
	if filepath.Base(files[0]) != ticket.ID+".csv" {
		t.Fatalf("幂等键文件名=%s ticket=%s", files[0], ticket.ID)
	}
	if st := runState(t, root, "星禾", ticket.RunID); st != run.StateCompleted {
		t.Fatalf("恢复后状态=%s notice=%s", st, shellNotice(s))
	}
}

func waitConfirmDialog(t *testing.T, tt *mygoui.Tester) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("确认 export_data？") && tt.HasText("拒绝") && tt.HasText("批准") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等不到确认对话框，现有 %q", tt.Texts())
}

func approvalState(t *testing.T, root, id, ticketID string) string {
	t.Helper()
	h, err := workspace.Open(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var state string
	if err := h.Runs.QueryRowContext(t.Context(), `SELECT state FROM approvals WHERE id = ?`, ticketID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func closeAnalysis(s *shell) {
	if s != nil && s.analysis != nil {
		_ = s.analysis.Close()
	}
}
