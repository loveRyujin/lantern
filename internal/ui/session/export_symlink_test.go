package session

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/tools"
	"github.com/loveRyujin/lantern/core/workspace"
)

func TestSecureExportsDirAcceptsTempDirEvalSymlinks(t *testing.T) {
	root := t.TempDir()
	h, err := workspace.Create(t.Context(), root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	dir, err := secureExportsDir(h.Dir)
	if err != nil {
		t.Fatalf("TempDir 工作区被误判：%v dir=%s", err, h.Dir)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(h.Dir, "exports"))
	if err != nil || dir != resolved {
		t.Fatalf("exports=%s resolved=%s err=%v", dir, resolved, err)
	}
}

func TestExportRejectsSymlinkExportsAndKeepsOutsideClean(t *testing.T) {
	tool, h, call := readyExport(t, "ap-link")
	outside := t.TempDir()
	exports := filepath.Join(h.Dir, "exports")
	if err := os.Remove(exports); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, exports); err != nil {
		t.Fatal(err)
	}
	_, err := tool.Execute(t.Context(), call)
	if err == nil || !strings.Contains(err.Error(), exportPathError) {
		t.Fatalf("符号链接 exports 没有被拒绝：%v", err)
	}
	if tool.Opens() != 0 {
		t.Fatalf("拒绝后仍打开敏感库 %d 次", tool.Opens())
	}
	matches, _ := filepath.Glob(filepath.Join(outside, "*"))
	if len(matches) != 0 {
		t.Fatalf("工作区外落下了文件：%v", matches)
	}
}

func TestExportRejectsSymlinkCSVWithoutFollowing(t *testing.T) {
	tool, h, call := readyExport(t, "ap-csv-link")
	outside := filepath.Join(t.TempDir(), "outside.csv")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(h.Dir, "exports", call.ApprovalID+".csv")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	_, err := tool.Execute(t.Context(), call)
	if err == nil {
		t.Fatal("目标 csv 是符号链接时仍然写出")
	}
	if tool.Opens() != 0 {
		t.Fatalf("符号链接 csv 仍打开敏感库 %d 次", tool.Opens())
	}
	body, err := os.ReadFile(outside)
	if err != nil || string(body) != "keep" {
		t.Fatalf("符号链接目标被改写：%s err=%v", body, err)
	}
}

func TestExportWritesOwnerOnlyFileInRealDir(t *testing.T) {
	tool, h, call := readyExport(t, "ap-mode")
	if _, err := tool.Execute(t.Context(), call); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.Dir, "exports", call.ApprovalID+".csv")
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("导出文件是符号链接")
	}
	if runtime.GOOS != "windows" {
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("csv 权限=%o", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(filepath.Join(h.Dir, "exports"))
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("exports 权限=%o", dirInfo.Mode().Perm())
		}
	}
	if err := tool.Confirm(t.Context(), h, call.ApprovalID, approval.ConsumeContext{
		RunID: call.RunID, StepID: call.StepID, ArgsHash: call.ArgsHash,
	}, exportObjectName); err == nil {
		t.Fatal("已消费确认单再次签发了凭证")
	}
}

func TestWriteExclusiveDoesNotFollowOrReplace(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "target.csv")
	if err := os.WriteFile(outside, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ap.csv")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := writeExclusiveFile(link, []byte("new"), 0o600); err == nil {
		t.Fatal("跟随符号链接写出了")
	}
	body, err := os.ReadFile(outside)
	if err != nil || string(body) != "old" {
		t.Fatalf("目标被改写：%s err=%v", body, err)
	}

	real := filepath.Join(dir, "real.csv")
	if err := writeExclusiveFile(real, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeExclusiveFile(real, []byte("two"), 0o600); err == nil {
		t.Fatal("已有文件被覆盖")
	}
	got, err := os.ReadFile(real)
	if err != nil || string(got) != "one" {
		t.Fatalf("内容=%s err=%v", got, err)
	}
}

func TestCreateExportsDirIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不核对 Unix 权限位")
	}
	root := t.TempDir()
	h, err := workspace.Create(t.Context(), root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	info, err := os.Stat(filepath.Join(h.Dir, "exports"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("新建 exports 权限=%o", info.Mode().Perm())
	}
}

func readyExport(t *testing.T, approvalID string) (*ExportTool, *workspace.Handle, tools.Call) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	h, err := workspace.Create(ctx, root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	args := []byte(`{"object":"user_contacts","fields":["phone","email"]}`)
	hash, err := approval.ParamsHash(args)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	runID := "run-" + approvalID
	if _, err := h.Runs.ExecContext(ctx, `
		INSERT INTO runs (id, state, version, context, created_at, updated_at)
		VALUES (?, 'completed', 0, '', ?, ?)`, runID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Runs.ExecContext(ctx, `
		INSERT INTO approvals (
			id, run_id, step_id, params_hash, params_json, decision, created_at, decided_at,
			workspace_id, action, export_object, expires_at, state, version
		) VALUES (?, ?, 'step', ?, ?, 'approve', ?, ?, ?, 'export_data', 'user_contacts', ?, 'approved', 1)`,
		approvalID, runID, hash, string(args), now, now, h.ID, time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	tool := NewExportTool()
	cc := approval.ConsumeContext{RunID: runID, StepID: "step", ArgsHash: hash}
	if err := tool.Confirm(ctx, h, approvalID, cc, exportObjectName); err != nil {
		t.Fatal(err)
	}
	call := tools.Call{
		Name: "export_data", ApprovalID: approvalID, WorkspaceID: h.ID,
		RunID: runID, StepID: "step", Args: args, ArgsHash: hash,
	}
	return tool, h, call
}
