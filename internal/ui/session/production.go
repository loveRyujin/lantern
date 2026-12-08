package session

import (
	"context"
	"fmt"

	"github.com/loveRyujin/lantern/core/approval"
	"github.com/loveRyujin/lantern/core/llm"
	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/tools"
	"github.com/loveRyujin/lantern/core/workspace"
)

// Production 是一次提问要装进注册表的生产工具。
// Embedder 绑当前工作区的 kb。Export 在循环内批准和 Resume 之间传递凭证。
type Production struct {
	Embedder rag.Embedder
	Export   *ExportTool
}

// NewProductionRunner 构造桌面生产循环。
// 每次提问的注册表是 search_docs、run_sql、run_python、export_data。
// 模型由 newProvider 提供，产品窗口传 grok 工厂。Demo 为假。
func NewProductionRunner(root string, waiter *Waiter, analysis *Analysis, newProvider func(string) llm.Provider, emb rag.Embedder) *LoopRunner {
	if analysis == nil {
		analysis = &Analysis{}
	}
	export := NewExportTool()
	return &LoopRunner{
		Root:        root,
		Waiter:      waiter,
		NewProvider: newProvider,
		Analysis:    analysis,
		Production:  &Production{Embedder: emb, Export: export},
	}
}

func (p *Production) open(ctx context.Context, h *workspace.Handle) ([]tools.Tool, func(context.Context, string, approval.ConsumeContext, string) error, error) {
	if p == nil || p.Embedder == nil || p.Export == nil || h == nil {
		return nil, nil, fmt.Errorf("session: 生产运行器未配置")
	}
	store, err := rag.NewSQLiteStore(ctx, h.KB, rag.IdentityOf(p.Embedder))
	if err != nil {
		return nil, nil, err
	}
	search, err := rag.NewSearchTool(p.Embedder, store)
	if err != nil {
		return nil, nil, err
	}
	export := p.Export
	confirm := func(ctx context.Context, id string, cc approval.ConsumeContext, object string) error {
		return export.Confirm(ctx, h, id, cc, object)
	}
	return []tools.Tool{search, export}, confirm, nil
}

// Assembly 是最近一次提问实际装进循环的模型和工具。测试用来核对实现，不参与执行。
type Assembly struct {
	Provider llm.Provider
	Tools    []tools.Tool
}

func (r *LoopRunner) remember(provider llm.Provider, list []tools.Tool) {
	if r == nil {
		return
	}
	copied := append([]tools.Tool(nil), list...)
	r.mu.Lock()
	r.lastProvider = provider
	r.lastTools = copied
	r.mu.Unlock()
}

// Assembly 返回最近一次提问注册的模型和工具副本。
func (r *LoopRunner) Assembly() Assembly {
	if r == nil {
		return Assembly{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return Assembly{Provider: r.lastProvider, Tools: append([]tools.Tool(nil), r.lastTools...)}
}

// ProductionKind 报告工具是哪一种生产实现。
// 桩和演示计数器分别是 stub、count，不把它们算作生产工具。
func ProductionKind(tool tools.Tool) string {
	if tool == nil {
		return ""
	}
	switch current := tool.(type) {
	case *rag.SearchTool:
		return "search_docs"
	case *ExportTool:
		return "export_data"
	case tools.Stub:
		return "stub"
	case *CountTool:
		return "count"
	case recorded:
		switch fmt.Sprintf("%T", current.inner) {
		case "pythonx.sqlTool":
			return "run_sql"
		case "pythonx.pythonTool":
			return "run_python"
		}
	}
	return "other"
}
