package session

import (
	"context"
	"errors"

	"github.com/loveRyujin/lantern/core/approval"
)

const (
	// DemoProductionExportNotice 是演示模式拒绝生产导出确认单时给用户的说明。
	DemoProductionExportNotice = "当前是演示模式，不能批准生产导出确认单。请先配置 API Key，再在生产模式下执行。确认单仍在待确认列表里。"
	// ProductionDemoExportNotice 是生产模式拒绝演示遗留确认单时给用户的说明。
	ProductionDemoExportNotice = "当前是生产模式，不能批准演示模式留下的确认单。确认单仍在待确认列表里。"
)

var (
	// ErrDemoProductionExport 表示演示窗口试图批准生产模式产生的导出确认单。
	ErrDemoProductionExport = errors.New(DemoProductionExportNotice)
	// ErrProductionDemoExport 表示生产窗口试图批准演示模式留下的导出确认单。
	ErrProductionDemoExport = errors.New(ProductionDemoExportNotice)
)

// CrossModeExport 报告 err 是否为跨模式拒绝。这类错误不得消费确认单，也不得改写运行终态。
func CrossModeExport(err error) bool {
	return errors.Is(err, ErrDemoProductionExport) || errors.Is(err, ErrProductionDemoExport)
}

// CheckExportMode 在批准前核对窗口模式和确认单来源。
// 演示窗口不能执行生产导出单，生产窗口不能执行演示遗留单。其它动作不拦截。
func CheckExportMode(demo, production bool, ticket approval.Ticket) error {
	if ticket.Action != "export_data" {
		return nil
	}
	prodTicket := ProductionExportTicket(ticket)
	if demo && prodTicket {
		return ErrDemoProductionExport
	}
	if production && !prodTicket {
		return ErrProductionDemoExport
	}
	return nil
}

// ProductionExportTicket 报告这张确认单是不是生产 export_data。
// 生产单的导出对象是 user_contacts；演示脚本用的是另一份对象名。
func ProductionExportTicket(ticket approval.Ticket) bool {
	if ticket.Action != "export_data" {
		return false
	}
	if ticket.ExportObject == exportObjectName {
		return true
	}
	object, _, err := parseExportArgs(ticket.Params)
	return err == nil && object == exportObjectName
}

// ModeApprover 在用户做出决定之后、状态机消费之前拦截跨模式批准。
// 拒绝和暂缓仍交给内层 Approver，确认单保持 pending。
type ModeApprover struct {
	Inner      approval.Approver
	Demo       bool
	Production bool
}

// Request 实现 approval.Approver。
func (m ModeApprover) Request(ctx context.Context, ticket approval.Ticket) (approval.Decision, error) {
	if m.Inner == nil {
		return approval.Decision{}, errors.New("session: 没有确认等待器")
	}
	decision, err := m.Inner.Request(ctx, ticket)
	if err != nil {
		return decision, err
	}
	if decision.Action == approval.ActionApprove {
		if err := CheckExportMode(m.Demo, m.Production, ticket); err != nil {
			return approval.Decision{}, err
		}
	}
	return decision, nil
}
