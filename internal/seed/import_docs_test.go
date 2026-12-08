package seed_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/workspace"
	"github.com/loveRyujin/lantern/internal/seed"
)

func TestImportMetricDocsWritesHandbookChunks(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	docs := t.TempDir()
	emb, err := rag.NewFakeEmbedder("fake:deterministic", 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"星禾", "云杉"} {
		h, err := workspace.Create(ctx, root, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(docs, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "# 手册\n\n引言\n\n## GMV\n\n" + id + "独有口径\n"
		if err := os.WriteFile(filepath.Join(dir, seed.MetricHandbook), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	imported, err := seed.ImportMetricDocs(ctx, root, docs, emb)
	if err != nil {
		t.Fatal(err)
	}
	if len(imported) != 2 || imported[0].Chunks == 0 || imported[1].DocID != seed.MetricDocID {
		t.Fatalf("导入结果 %+v", imported)
	}
	h, err := workspace.Open(ctx, root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var text string
	if err := h.KB.QueryRowContext(ctx, `SELECT text FROM chunks WHERE text LIKE ?`, "%星禾独有口径%").Scan(&text); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "云杉独有口径") {
		t.Fatal("星禾的 kb 写入了云杉口径")
	}
	again, err := seed.ImportMetricDocs(ctx, root, docs, emb)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Chunks == 0 {
		t.Fatal("再次导入没有写回片段")
	}

	os.Remove(filepath.Join(docs, "云杉", seed.MetricHandbook))
	if _, err := seed.ImportMetricDocs(ctx, root, docs, emb); err == nil {
		t.Fatal("缺少手册时导入成功了")
	}
}

func TestImportMetricDocsRejectsUnavailableEmbedder(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	docs := t.TempDir()
	h, err := workspace.Create(ctx, root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(docs, "星禾")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "# 手册\n\n引言\n\n## GMV\n\n星禾独有口径\n"
	if err := os.WriteFile(filepath.Join(dir, seed.MetricHandbook), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = seed.ImportMetricDocs(ctx, root, docs, downEmbedder{})
	if err == nil || !strings.Contains(err.Error(), "embedding_unavailable") {
		t.Fatalf("err=%v", err)
	}
	h, err = workspace.Open(ctx, root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var n int
	if err := h.KB.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("嵌入不可用仍写入了 %d 个片段", n)
	}
}

type downEmbedder struct{}

func (downEmbedder) ID() string { return "ollama:bge-m3" }
func (downEmbedder) Dim() int   { return rag.DefaultOllamaDim }
func (downEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		return nil, nil
	}
	return nil, &rag.EmbedderUnavailableError{
		Reason:   rag.EmbedderUnreachable,
		Guidance: "无法连接本机 Ollama",
	}
}
