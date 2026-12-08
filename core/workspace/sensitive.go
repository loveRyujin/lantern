package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"unicode"

	"github.com/loveRyujin/lantern/core/approval"
)

// actionExportData 是会打开敏感库的那一次工具调用。
// 写操作或其他确认单即使已批准，也不能用来签发导出凭证。
const actionExportData = "export_data"

// exportGrant 是签发记录。同一张确认单在一个工作区里只能签发一次。
type exportGrant struct {
	approvalID string
	opening    bool
	used       bool
}

// ExportGrant 是对照 runs.approvals 里一条已批准导出确认后签发的凭证。
// 只有 [Handle.ConfirmExport] 能签发。字段不导出，包外写不出一张能通过校验的凭证。
// 凭证绑在签发它的工作区上，只能成功打开一次 sensitive.db。
type ExportGrant struct {
	h          *Handle
	id         uint64
	approvalID string
}

// ApprovalID 返回这张凭证对应的确认单标识。
func (g ExportGrant) ApprovalID() string { return g.approvalID }

// ConfirmExport 在 runs.approvals 里找到一条可用的导出确认后签发凭证。
//
// cc 由调用方按当前运行和步骤填好。状态机拿它和确认单逐项比较，
// 不会从确认单自己反推运行或步骤。任何一项对不上都返回 approval_mismatch，
// 确认单保持原状。
//
// 记录必须已经存在，并且同时满足：状态是 approved、动作是 export_data、
// workspace_id 等于这个工作区、export_object 等于 exportObject、
// expires_at 晚于现在。签发成功会把状态改成 consumed，
// 所以同一张确认单不能再签发第二次。本方法不创建、不打开 sensitive.db。
// 任意字符串、未批准、已拒绝、别的工作区、别的导出对象、过期或重放都返回
// [ErrExportUnconfirmed]，错误码是 export_unconfirmed。
func (h *Handle) ConfirmExport(ctx context.Context, approvalID string, cc approval.ConsumeContext, exportObject string) (ExportGrant, error) {
	if err := ctx.Err(); err != nil {
		return ExportGrant{}, err
	}
	if h == nil || h.Runs == nil {
		return ExportGrant{}, ErrExportUnconfirmed
	}
	if err := validateApprovalID(approvalID); err != nil {
		return ExportGrant{}, err
	}
	if err := validateExportObject(exportObject); err != nil {
		return ExportGrant{}, err
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return ExportGrant{}, fmt.Errorf("workspace: closed: %w", ErrExportUnconfirmed)
	}
	if err := h.consumeApproval(ctx, approvalID, cc, exportObject); err != nil {
		return ExportGrant{}, err
	}
	return h.mint(approvalID)
}

// GrantConsumedExport 给一张已经被本进程消费掉的导出确认补发一次性凭证。
//
// 循环内批准走 [Handle.ConfirmExport]：它自己消费确认单再签发凭证。
// 从待确认列表重开时，Resume 先在同一个事务里消费确认单并写下 executing，
// 之后工具才运行，这时确认单已经不是 approved，再调 ConfirmExport 会失败。
// 本方法不消费、不改确认单，只核对它已经是 consumed，并且工作区、动作、
// 导出对象、运行、步骤和参数哈希都与 cc 一致，然后签发一张凭证。
// 同一张确认单在这个进程里只能签发一次。伪造、尚未消费、对象或工作区不符、
// 再要一次，都返回 [ErrExportUnconfirmed]，并且不打开 sensitive.db。
func (h *Handle) GrantConsumedExport(ctx context.Context, approvalID string, cc approval.ConsumeContext, exportObject string) (ExportGrant, error) {
	if err := ctx.Err(); err != nil {
		return ExportGrant{}, err
	}
	if h == nil || h.Runs == nil {
		return ExportGrant{}, ErrExportUnconfirmed
	}
	if err := validateApprovalID(approvalID); err != nil {
		return ExportGrant{}, err
	}
	if err := validateExportObject(exportObject); err != nil {
		return ExportGrant{}, err
	}
	var runID, stepID, hash, workspaceID, action, object, state string
	err := h.Runs.QueryRowContext(ctx, `
		SELECT run_id, step_id, params_hash, workspace_id, action, export_object, state
		FROM approvals WHERE id = ?`, approvalID,
	).Scan(&runID, &stepID, &hash, &workspaceID, &action, &object, &state)
	if err != nil {
		return ExportGrant{}, fmt.Errorf("workspace: approval: %w", ErrExportUnconfirmed)
	}
	if state != string(approval.StateConsumed) || action != actionExportData || workspaceID != h.ID || object != exportObject ||
		runID != cc.RunID || stepID != cc.StepID || hash != cc.ArgsHash {
		return ExportGrant{}, ErrExportUnconfirmed
	}
	return h.mint(approvalID)
}

func (h *Handle) mint(approvalID string) (ExportGrant, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ExportGrant{}, fmt.Errorf("workspace: closed: %w", ErrExportUnconfirmed)
	}
	if h.minted == nil {
		h.minted = map[string]struct{}{}
	}
	if _, ok := h.minted[approvalID]; ok {
		return ExportGrant{}, ErrExportUnconfirmed
	}
	h.minted[approvalID] = struct{}{}
	h.nextGrant++
	id := h.nextGrant
	if h.grants == nil {
		h.grants = map[uint64]*exportGrant{}
	}
	h.grants[id] = &exportGrant{approvalID: approvalID}
	return ExportGrant{h: h, id: id, approvalID: approvalID}, nil
}

// OpenSensitive 用确认凭证打开 sensitive.db，返回带 ATTACH 防护的连接。
// 凭证为零、伪造、属于其他工作区、已经用过，或工作区已关闭时，返回 [ErrExportUnconfirmed]，
// 并且不会创建或打开文件。同一张凭证只能成功打开一次。
// 调用方可以 Close 返回的连接；[Handle.Close] 也会关掉还开着的连接。
func (h *Handle) OpenSensitive(ctx context.Context, grant ExportGrant) (*sql.DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := h.reserve(grant); err != nil {
		return nil, err
	}
	db, err := openDB(ctx, filepath.Join(h.Dir, fileSensitive), sensitiveMigrations, "migrations/sensitive", nil)
	if err != nil {
		h.release(grant.id)
		return nil, fmt.Errorf("workspace: sensitive: %w", err)
	}
	if err := h.commit(grant.id, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func (h *Handle) consumeApproval(ctx context.Context, approvalID string, cc approval.ConsumeContext, exportObject string) error {
	err := approval.New(h.Runs).ConsumeForExport(ctx, approvalID, cc, h.ID, exportObject)
	return mapExportError(err)
}

func mapExportError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, approval.ErrMismatch) || errors.Is(err, approval.ErrSnapshotMismatch) {
		return err
	}
	if errors.Is(err, ErrExportUnconfirmed) {
		return err
	}
	return fmt.Errorf("workspace: approval: %w: %w", ErrExportUnconfirmed, err)
}

func (h *Handle) reserve(grant ExportGrant) error {
	if h == nil || grant.h != h || grant.id == 0 || grant.approvalID == "" {
		return fmt.Errorf("workspace: sensitive: %w", ErrExportUnconfirmed)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return fmt.Errorf("workspace: sensitive: closed: %w", ErrExportUnconfirmed)
	}
	g := h.grants[grant.id]
	if g == nil || g.used || g.opening || g.approvalID != grant.approvalID {
		return fmt.Errorf("workspace: sensitive: %w", ErrExportUnconfirmed)
	}
	g.opening = true
	return nil
}

func (h *Handle) release(id uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.grants[id]
	if g != nil && !g.used {
		g.opening = false
	}
}

func (h *Handle) commit(id uint64, db *sql.DB) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.grants[id]
	if h.closed || g == nil || g.used || !g.opening {
		return fmt.Errorf("workspace: sensitive: %w", ErrExportUnconfirmed)
	}
	g.opening = false
	g.used = true
	h.sensitive = append(h.sensitive, db)
	return nil
}

func validateApprovalID(id string) error {
	if err := validateToken(id); err != nil {
		return fmt.Errorf("workspace: approval id: %w", errors.Join(ErrExportUnconfirmed, ErrInvalidApproval))
	}
	return nil
}

func validateExportObject(object string) error {
	if err := validateToken(object); err != nil {
		return fmt.Errorf("workspace: export object: %w", errors.Join(ErrExportUnconfirmed, ErrInvalidApproval))
	}
	return nil
}

func validateToken(id string) error {
	if id == "" || len(id) > 256 {
		return ErrInvalidApproval
	}
	for _, r := range id {
		if r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
			return ErrInvalidApproval
		}
	}
	return nil
}
