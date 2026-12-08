package seed

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/workspace"
)

// MetricHandbook 是示例口径文档的文件名。每个工作区目录里放一份。
const MetricHandbook = "指标口径手册.md"

// MetricDocID 是导入 kb 时使用的文档标识。再次导入会替换同一篇。
const MetricDocID = "metric-handbook"

// ImportedDoc 是一个工作区的导入结果。
type ImportedDoc struct {
	WorkspaceID string
	Chunks      int
	DocID       string
}

// ImportMetricDocs 用调用方给的 Embedder，把 docs/<工作区>/指标口径手册.md 导入该工作区的 kb。
// 产品命令传入真实的 Ollama Embedder。这里不打开窗口，也不写导入界面。
// 工作区缺少手册，或 Embedder 不可用时返回错误，不把空向量写进库。
func ImportMetricDocs(ctx context.Context, root, docs string, embedder rag.Embedder) ([]ImportedDoc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if embedder == nil {
		return nil, fmt.Errorf("seed: 导入口径需要 Embedder")
	}
	if root == "" {
		var err error
		root, err = workspace.DefaultRoot()
		if err != nil {
			return nil, err
		}
	}
	entries, err := workspace.List(root)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("seed: 数据目录里没有工作区")
	}
	var out []ImportedDoc
	for _, entry := range entries {
		path := filepath.Join(docs, entry.ID, MetricHandbook)
		if _, err := os.Stat(path); err != nil {
			return out, fmt.Errorf("seed: %s 缺少%s: %w", entry.ID, MetricHandbook, err)
		}
		h, err := workspace.Open(ctx, root, entry.ID)
		if err != nil {
			return out, err
		}
		res, impErr := rag.ImportFile(ctx, h.KB, embedder, path, MetricDocID, rag.WithStrategy(rag.StrategyStructural))
		closeErr := h.Close()
		if impErr != nil {
			return out, fmt.Errorf("seed: 导入 %s: %w", entry.ID, impErr)
		}
		if closeErr != nil {
			return out, closeErr
		}
		out = append(out, ImportedDoc{WorkspaceID: entry.ID, Chunks: res.Chunks, DocID: res.DocID})
	}
	return out, nil
}
