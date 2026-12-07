package ui

import (
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/events"
	"github.com/loveRyujin/lantern/core/run"
	"github.com/loveRyujin/lantern/core/workspace"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

// TestResumeWriteLockKeepsSessionAndTicket 占住真实写锁，让桌面重开路径上的 Resume 返回 run.ErrBusy。
// 会话消息不能标成失败，库里仍是 awaiting_approval，票仍可重开；锁放开后由用户重开，工具只执行 1 次。
func TestResumeWriteLockKeepsSessionAndTicket(t *testing.T) {
	ctx := t.Context()
	const (
		ws       = "星禾"
		runID    = "run-busy"
		ticketID = "ticket-busy"
	)
	root := t.TempDir()
	h, err := workspace.Create(ctx, root, ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	tool := session.NewExportCounter()
	waiter := session.NewWaiter()
	runner := &session.LoopRunner{Root: root, Waiter: waiter, Tool: tool, Demo: true}
	s, err := newShell(ctx, Options{
		Root:       root,
		Workspaces: []session.Workspace{{ID: ws}},
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.post = func(fn func()) { s.hops <- fn }
	if s.state.ActiveID() != ws {
		t.Fatalf("当前工作区 %s", s.state.ActiveID())
	}
	th := s.state.Thread(ws)
	th.Messages = append(th.Messages, session.Message{ID: 1, Role: session.RoleAssistant, RunID: runID, Text: "导出还在等确认"})

	params := []byte(`{"a":1}`)
	sum, err := approval.ParamsHash(params)
	if err != nil {
		t.Fatal(err)
	}
	db, err := workspace.OpenPrepared(ctx, root, ws)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Runs.ExecContext(ctx, `
		INSERT INTO runs (id, state, version, context, created_at, updated_at)
		VALUES (?, ?, 0, '', ?, ?)`, runID, run.StateAwaitingApproval, now, now); err != nil {
		t.Fatal(err)
	}
	ticket := approval.Ticket{
		ID: ticketID, RunID: runID, StepID: "step-busy", WorkspaceID: ws,
		Action: "export_data", ExportObject: "contacts",
		Params: params, ParamsHash: sum, ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := approval.New(db.Runs).Create(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s.reloadList()
	if got := shellList(s); len(got) != 1 || got[0].ID != ticketID {
		t.Fatalf("待确认列表 %+v", got)
	}

	locker, err := workspace.OpenPrepared(ctx, root, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	conn, err := locker.Runs.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	locked := true
	unlock := func() {
		if !locked {
			return
		}
		locked = false
		_, _ = conn.ExecContext(ctx, `ROLLBACK`)
	}
	defer unlock()

	tt := tester(s)
	tt.Frame()
	s.reopen(ticket)
	deadline := time.Now().Add(8 * time.Second)
	for !tt.HasText("批准") {
		tt.Frame()
		if time.Now().After(deadline) {
			t.Fatalf("重开没有确认框 notice=%q texts=%q", shellNotice(s), tt.Texts())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tt.Click("批准"); err != nil {
		t.Fatal(err)
	}
	approvedAt := time.Now()
	// 生产上的重试预算和连接 busy_timeout 都是 5 秒。写锁一直占着时，
	// Resume 要等预算用完才返回 ErrBusy，不会提前成功。
	deadline = time.Now().Add(20 * time.Second)
	for shellNotice(s) != resumeBusyNotice {
		tt.Frame()
		if time.Now().After(deadline) {
			t.Fatalf("没有提示库正忙 notice=%q phase=%s n=%d", shellNotice(s), s.state.Phase(), tool.N())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if waited := time.Since(approvedAt); waited < 4*time.Second {
		t.Fatalf("重试预算还没用完就返回了：%v", waited)
	}

	msg := assistantByRun(s, runID)
	if msg.Status == events.DoneFailed || msg.Done || s.state.Phase() == "失败" {
		t.Fatalf("会话被标失败 status=%q done=%v phase=%s note=%q", msg.Status, msg.Done, s.state.Phase(), msg.Note)
	}
	if tool.N() != 0 {
		t.Fatalf("锁还在时执行了 %d 次", tool.N())
	}
	if got := runStateOf(t, root, ws, runID); got != run.StateAwaitingApproval {
		t.Fatalf("运行 %s", got)
	}
	if got := approvalStateOf(t, root, ws, ticketID); got != string(approval.StatePending) {
		t.Fatalf("确认单 %s", got)
	}
	if got := shellList(s); len(got) != 1 || got[0].ID != ticketID {
		t.Fatalf("失败后列表 %+v", got)
	}

	unlock()
	settled := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(settled) {
		tt.Frame()
		time.Sleep(20 * time.Millisecond)
	}
	if tool.N() != 0 || shellNotice(s) != resumeBusyNotice {
		t.Fatalf("放开锁之后自己又试了 n=%d notice=%q", tool.N(), shellNotice(s))
	}

	tt.Frame()
	if err := tt.Click("重开 " + ticketID); err != nil {
		t.Fatalf("重开：%v texts=%q", err, tt.Texts())
	}
	deadline = time.Now().Add(8 * time.Second)
	for !tt.HasText("批准") {
		tt.Frame()
		if time.Now().After(deadline) {
			t.Fatalf("第二次重开没有确认框 texts=%q", tt.Texts())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tt.Click("批准"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(8 * time.Second)
	for tool.N() != 1 || shellNotice(s) != "已按冻结参数执行一次。没有继续问模型。" {
		tt.Frame()
		if time.Now().After(deadline) {
			t.Fatalf("重开后 n=%d notice=%q phase=%s", tool.N(), shellNotice(s), s.state.Phase())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := runStateOf(t, root, ws, runID); got != run.StateCompleted {
		t.Fatalf("最终运行 %s", got)
	}
	if got := approvalStateOf(t, root, ws, ticketID); got != string(approval.StateConsumed) {
		t.Fatalf("最终确认单 %s", got)
	}
	if tool.N() != 1 {
		t.Fatalf("执行 %d 次", tool.N())
	}
	done := assistantByRun(s, runID)
	if done.Status != events.DoneCompleted {
		t.Fatalf("完成后会话 %q", done.Status)
	}
}

func assistantByRun(s *shell, runID string) session.Message {
	th := s.state.Thread(s.state.ActiveID())
	for i := range th.Messages {
		if th.Messages[i].RunID == runID {
			return th.Messages[i]
		}
	}
	return session.Message{}
}

func runStateOf(t *testing.T, root, ws, runID string) string {
	t.Helper()
	return scalar(t, root, ws, `SELECT state FROM runs WHERE id = ?`, runID)
}

func approvalStateOf(t *testing.T, root, ws, ticketID string) string {
	t.Helper()
	return scalar(t, root, ws, `SELECT state FROM approvals WHERE id = ?`, ticketID)
}

func scalar(t *testing.T, root, ws, q, arg string) string {
	t.Helper()
	h, err := workspace.OpenPrepared(t.Context(), root, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var out string
	if err := h.Runs.QueryRowContext(t.Context(), q, arg).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}
