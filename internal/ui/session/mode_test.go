package session

import (
	"errors"
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/run"
	"github.com/loveRyujin/lantern/core/workspace"
)

func TestCheckExportModeIsolatesDemoAndProduction(t *testing.T) {
	prod := approval.Ticket{
		Action: "export_data", ExportObject: exportObjectName,
		Params: []byte(`{"object":"user_contacts","fields":["phone"]}`),
	}
	demo := approval.Ticket{
		Action: "export_data", ExportObject: "**不要执行**\nDROP TABLE users",
		Params: []byte(`{"object":"**不要执行**","fields":["phone"]}`),
	}
	if err := CheckExportMode(true, false, prod); !errors.Is(err, ErrDemoProductionExport) {
		t.Fatalf("演示批准生产单 err=%v", err)
	}
	if err := CheckExportMode(false, true, demo); !errors.Is(err, ErrProductionDemoExport) {
		t.Fatalf("生产批准演示单 err=%v", err)
	}
	if err := CheckExportMode(true, false, demo); err != nil {
		t.Fatalf("演示批准演示单 err=%v", err)
	}
	if err := CheckExportMode(false, true, prod); err != nil {
		t.Fatalf("生产批准生产单 err=%v", err)
	}
}

func TestModeApproverDoesNotConsumeDemoTicketInProduction(t *testing.T) {
	ctx := t.Context()
	r, tool, w, root := newFlow(t, "星禾")
	done := startAsk(ctx, r, "星禾", "演示单", "run-cross")
	tk := waitTicket(t, w, "run-cross")
	if ProductionExportTicket(tk) {
		t.Fatal("演示确认单被识别成了生产单")
	}
	if err := w.Deliver(tk.ID, approval.Decision{Action: approval.ActionDefer}); err != nil {
		t.Fatal(err)
	}
	waitAsk(t, done)

	h := openWS(t, root, "星禾")
	defer h.Close()
	svc := run.New(h.Runs)
	svc.SetApprover(ModeApprover{Inner: w, Demo: false, Production: true})
	svc.SetExecutor(tool.Execute)
	errc := make(chan error, 1)
	go func() {
		_, err := w.Resume(ctx, svc, "run-cross")
		errc <- err
	}()
	again := waitTicket(t, w, "run-cross")
	if err := w.Deliver(again.ID, approval.Decision{Action: approval.ActionApprove}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrProductionDemoExport) {
			t.Fatalf("跨模式批准 err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Resume 没有返回")
	}
	assertTicketStillPending(t, root, "星禾", tk.ID, "run-cross")
	if tool.N() != 0 {
		t.Fatalf("跨模式批准执行了 %d 次", tool.N())
	}

	svc.SetApprover(ModeApprover{Inner: w, Demo: true, Production: false})
	errc = make(chan error, 1)
	go func() {
		_, err := w.Resume(ctx, svc, "run-cross")
		errc <- err
	}()
	again = waitTicket(t, w, "run-cross")
	if err := w.Deliver(again.ID, approval.Decision{Action: approval.ActionApprove}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err != nil || tool.N() != 1 {
			t.Fatalf("回到演示后批准 err=%v n=%d", err, tool.N())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("演示 Resume 没有返回")
	}
}

func TestModeApproverDoesNotConsumeProductionTicketInDemo(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	h, err := workspace.Create(ctx, root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Runs.ExecContext(ctx, `
		INSERT INTO runs (id, state, version, context, created_at, updated_at)
		VALUES ('run-prod', 'awaiting_approval', 0, '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	params := []byte(`{"object":"user_contacts","fields":["phone","email"]}`)
	sum, err := approval.ParamsHash(params)
	if err != nil {
		t.Fatal(err)
	}
	ticket := approval.Ticket{
		ID: "ap-prod", RunID: "run-prod", StepID: "step-prod", WorkspaceID: "星禾",
		Action: "export_data", ExportObject: exportObjectName, Params: params, ParamsHash: sum,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := approval.New(h.Runs).Create(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	w := NewWaiter()
	tool := NewExportCounter()
	opened := openWS(t, root, "星禾")
	defer opened.Close()
	svc := run.New(opened.Runs)
	svc.SetApprover(ModeApprover{Inner: w, Demo: true, Production: false})
	svc.SetExecutor(tool.Execute)
	errc := make(chan error, 1)
	go func() {
		_, err := w.Resume(ctx, svc, "run-prod")
		errc <- err
	}()
	shown := waitTicket(t, w, "run-prod")
	if !ProductionExportTicket(shown) {
		t.Fatalf("没有识别成生产单：%+v", shown)
	}
	if err := w.Deliver(shown.ID, approval.Decision{Action: approval.ActionApprove}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrDemoProductionExport) {
			t.Fatalf("演示批准生产单 err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Resume 没有返回")
	}
	if tool.N() != 0 {
		t.Fatalf("演示计数器执行了 %d 次", tool.N())
	}
	assertTicketStillPending(t, root, "星禾", "ap-prod", "run-prod")
}

func TestModeApproverRejectStillWorks(t *testing.T) {
	ctx := t.Context()
	r, tool, w, root := newFlow(t, "星禾")
	done := startAsk(ctx, r, "星禾", "拒绝", "run-reject-mode")
	tk := waitTicket(t, w, "run-reject-mode")
	if err := w.Deliver(tk.ID, approval.Decision{Action: approval.ActionDefer}); err != nil {
		t.Fatal(err)
	}
	waitAsk(t, done)

	h := openWS(t, root, "星禾")
	defer h.Close()
	svc := run.New(h.Runs)
	svc.SetApprover(ModeApprover{Inner: w, Demo: false, Production: true})
	svc.SetExecutor(tool.Execute)
	errc := make(chan error, 1)
	go func() {
		_, err := w.Resume(ctx, svc, "run-reject-mode")
		errc <- err
	}()
	again := waitTicket(t, w, "run-reject-mode")
	if err := w.Deliver(again.ID, approval.Decision{Action: approval.ActionReject}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err != nil || tool.N() != 0 {
			t.Fatalf("拒绝 err=%v n=%d", err, tool.N())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("拒绝没有返回")
	}
	if runState(t, root, "星禾", "run-reject-mode") != run.StateRejected {
		t.Fatalf("状态=%s", runState(t, root, "星禾", "run-reject-mode"))
	}
}

func assertTicketStillPending(t *testing.T, root, ws, ticketID, runID string) {
	t.Helper()
	row := readTicketRow(t, root, ws, ticketID)
	if row.state != string(approval.StatePending) {
		t.Fatalf("确认单状态=%s", row.state)
	}
	if runState(t, root, ws, runID) != run.StateAwaitingApproval {
		t.Fatalf("运行状态=%s", runState(t, root, ws, runID))
	}
	list, err := ReadPending(t.Context(), root, ws, time.Now())
	if err != nil || len(list) != 1 || list[0].ID != ticketID {
		t.Fatalf("待确认=%+v err=%v", list, err)
	}
}
