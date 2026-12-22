package session

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/errcode"
	"github.com/loveRyujin/lantern/core/tools"
	"github.com/loveRyujin/lantern/core/workspace"
)

// exportObjectName 是 sensitive.db 里唯一允许导出的表。
// 字段只接受这三列。对象或字段不在名单里时不打开库。
const exportObjectName = "user_contacts"

// ExportTool 是生产 export_data。
// 确认之后经 ConfirmExport 或 GrantConsumedExport 拿到一次性凭证，再 OpenSensitive，
// 把确认单里冻结的对象和字段写成 CSV。交给模型的只有行数、文件名和幂等键。
type ExportTool struct {
	mu    sync.Mutex
	ready map[string]exportReady
	opens atomic.Int64
}

type exportReady struct {
	h     *workspace.Handle
	grant workspace.ExportGrant
}

// NewExportTool 构造生产导出工具。同一个实例给循环内批准和 Resume 共用。
func NewExportTool() *ExportTool {
	return &ExportTool{ready: map[string]exportReady{}}
}

// Spec 实现 tools.Tool。名字和 Schema 与 tools.SpecExportData 相同。
func (t *ExportTool) Spec() tools.Spec { return tools.SpecExportData }

// Opens 返回本工具调用 OpenSensitive 的次数。拒绝、暂缓和伪造确认都是 0。
func (t *ExportTool) Opens() int64 {
	if t == nil {
		return 0
	}
	return t.opens.Load()
}

// Confirm 供循环的 ExportConfirm 使用：消费仍是 approved 的确认单并记下凭证。
func (t *ExportTool) Confirm(ctx context.Context, h *workspace.Handle, approvalID string, cc approval.ConsumeContext, object string) error {
	if t == nil || h == nil {
		return exportUnconfirmed()
	}
	grant, err := h.ConfirmExport(ctx, approvalID, cc, object)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.ready[approvalID] = exportReady{h: h, grant: grant}
	t.mu.Unlock()
	return nil
}

// Execute 只在已经有凭证时打开敏感库并写文件。没有凭证、文件已经存在、
// 对象或字段不在允许名单里，都直接返回 export_unconfirmed，不打开库。
func (t *ExportTool) Execute(ctx context.Context, call tools.Call) (tools.Result, error) {
	if err := ctx.Err(); err != nil {
		return tools.Result{}, err
	}
	ready, ok := t.take(call.ApprovalID)
	if !ok || ready.h == nil || call.WorkspaceID != ready.h.ID {
		return tools.Result{}, exportUnconfirmed()
	}
	fields, key, err := exportPlan(call)
	if err != nil {
		return tools.Result{}, err
	}
	exportsDir, err := secureExportsDir(ready.h.Dir)
	if err != nil {
		return tools.Result{}, err
	}
	path := filepath.Join(exportsDir, key+".csv")
	if _, statErr := os.Lstat(path); statErr == nil {
		return tools.Result{}, exportUnconfirmed()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return tools.Result{}, exportUnconfirmed()
	}
	query, err := contactQuery(fields)
	if err != nil {
		return tools.Result{}, err
	}
	t.opens.Add(1)
	db, err := ready.h.OpenSensitive(ctx, ready.grant)
	if err != nil {
		return tools.Result{}, err
	}
	body, rows, err := readContacts(ctx, db, fields, query, key)
	_ = db.Close()
	if err != nil {
		return tools.Result{}, err
	}
	if err := writeExportFile(path, body); err != nil {
		return tools.Result{}, err
	}
	payload, err := json.Marshal(map[string]any{
		"rows":            rows,
		"file":            filepath.Base(path),
		"idempotency_key": key,
	})
	if err != nil {
		return tools.Result{}, err
	}
	summary := fmt.Sprintf("导出完成：%d 行，文件 %s，幂等键 %s", rows, filepath.Base(path), key)
	return tools.Result{Content: string(payload), Summary: summary}, nil
}

func (t *ExportTool) take(id string) (exportReady, bool) {
	if t == nil || id == "" {
		return exportReady{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ready, ok := t.ready[id]
	if ok {
		delete(t.ready, id)
	}
	return ready, ok
}

func (t *ExportTool) bindConsumed(ctx context.Context, h *workspace.Handle, call tools.Call) error {
	if t == nil || h == nil || call.Name != "export_data" || call.WorkspaceID != h.ID {
		return exportUnconfirmed()
	}
	object, _, err := parseExportArgs(call.Args)
	if err != nil {
		return err
	}
	grant, err := h.GrantConsumedExport(ctx, call.ApprovalID, approval.ConsumeContext{
		RunID:    call.RunID,
		StepID:   call.StepID,
		ArgsHash: call.ArgsHash,
	}, object)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.ready[call.ApprovalID] = exportReady{h: h, grant: grant}
	t.mu.Unlock()
	return nil
}

// PrepareExportResume 在 Resume 已经消费确认单之后、执行工具之前补发凭证。
// 不是生产导出工具时什么也不做，演示用的计数器照旧执行。
func PrepareExportResume(ctx context.Context, tool tools.Tool, h *workspace.Handle, call tools.Call) error {
	exp, ok := tool.(*ExportTool)
	if !ok || call.Name != "export_data" {
		return nil
	}
	return exp.bindConsumed(ctx, h, call)
}

func exportPlan(call tools.Call) (fields []string, key string, err error) {
	object, fields, err := parseExportArgs(call.Args)
	if err != nil {
		return nil, "", err
	}
	if object != exportObjectName {
		return nil, "", exportUnconfirmed()
	}
	key = call.ApprovalID
	if !exportFileKey(key) {
		return nil, "", exportUnconfirmed()
	}
	return fields, key, nil
}

func parseExportArgs(raw []byte) (object string, fields []string, err error) {
	var body struct {
		Object string   `json:"object"`
		Fields []string `json:"fields"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", nil, exportUnconfirmed()
	}
	object = body.Object
	if object != exportObjectName {
		return "", nil, exportUnconfirmed()
	}
	if len(body.Fields) == 0 {
		return object, []string{"user_id", "phone", "email"}, nil
	}
	seen := map[string]bool{}
	for _, field := range body.Fields {
		switch field {
		case "user_id", "phone", "email":
			if seen[field] {
				return "", nil, exportUnconfirmed()
			}
			seen[field] = true
			fields = append(fields, field)
		default:
			return "", nil, exportUnconfirmed()
		}
	}
	return object, fields, nil
}

func contactQuery(fields []string) (string, error) {
	cols := make([]string, len(fields))
	for i, field := range fields {
		switch field {
		case "user_id", "phone", "email":
			cols[i] = `"` + field + `"`
		default:
			return "", exportUnconfirmed()
		}
	}
	return `SELECT ` + strings.Join(cols, ", ") + ` FROM "user_contacts" ORDER BY "user_id"`, nil
}

func readContacts(ctx context.Context, db *sql.DB, fields []string, query, key string) ([]byte, int, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, 0, exportUnconfirmed()
	}
	defer rows.Close()
	var buf bytes.Buffer
	if _, err := fmt.Fprintf(&buf, "# idempotency_key=%s\n", key); err != nil {
		return nil, 0, err
	}
	w := csv.NewWriter(&buf)
	if err := w.Write(fields); err != nil {
		return nil, 0, err
	}
	n := 0
	for rows.Next() {
		dest := make([]string, len(fields))
		ptrs := make([]any, len(fields))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, 0, exportUnconfirmed()
		}
		if err := w.Write(dest); err != nil {
			return nil, 0, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, 0, exportUnconfirmed()
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), n, nil
}

const (
	exportsDirMode  = 0o700
	exportFileMode  = 0o600
	exportsDirName  = "exports"
	exportPathError = "导出目录不在工作区内，或不是真实目录"
)

// secureExportsDir 在写敏感文件前确认 exports 是工作区内的真实目录。
// 工作区路径先 EvalSymlinks，避免 macOS 上 /var 与 /private/var 被误判成逃逸。
func secureExportsDir(workspaceDir string) (string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", errors.New(exportPathError)
	}
	resolvedWS, err := filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		return "", errors.New(exportPathError)
	}
	exportsPath := filepath.Join(workspaceDir, exportsDirName)
	info, err := os.Lstat(exportsPath)
	if err != nil {
		return "", errors.New(exportPathError)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New(exportPathError)
	}
	resolvedExports, err := filepath.EvalSymlinks(exportsPath)
	if err != nil {
		return "", errors.New(exportPathError)
	}
	if resolvedExports != filepath.Join(resolvedWS, exportsDirName) {
		return "", errors.New(exportPathError)
	}
	rel, err := filepath.Rel(resolvedWS, resolvedExports)
	if err != nil || rel != exportsDirName {
		return "", errors.New(exportPathError)
	}
	if err := os.Chmod(resolvedExports, exportsDirMode); err != nil {
		return "", err
	}
	return resolvedExports, nil
}

func writeExportFile(path string, body []byte) error {
	if err := writeExclusiveFile(path, body, exportFileMode); err != nil {
		return err
	}
	return os.Chmod(path, exportFileMode)
}

func exportFileKey(id string) bool {
	if id == "" || len(id) > 200 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

func exportUnconfirmed() error {
	return &tools.Error{
		Code:    string(errcode.ExportUnconfirmed),
		Message: "导出未经确认",
		Err:     workspace.ErrExportUnconfirmed,
	}
}
