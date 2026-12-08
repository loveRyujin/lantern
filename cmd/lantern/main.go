// Command lantern 是桌面端入口。
//
// 界面只经过 internal/ui。这里不 import mygo，Core 也不 import mygo。
//
//	CGO_ENABLED=0 go run ./cmd/lantern
//	CGO_ENABLED=0 go run ./cmd/lantern -root /tmp/lantern-demo -check -shot /tmp/lantern-window.png
//	CGO_ENABLED=0 go run ./cmd/lantern -root /tmp/lantern-demo -workspace 星禾 -trace ui-0123…
//
// 每次启动先对每个工作区跑一次 Recover（启动扫描）。有提问、确认单或恢复执行在进行时，
// 关窗口或第一个 SIGINT/SIGTERM 会弹拦截框；第二个信号直接退出，留给下次启动扫描。
//
// -pyrt-root 是显式的可信准备：首次会建 venv 并按哈希锁安装 pandas、matplotlib。
// 准备好后窗口改用场景 1 出图演示，工作区需要先 make seed。
//
//	CGO_ENABLED=0 go run ./cmd/lantern -root /tmp/lantern-demo -pyrt-root /tmp/lantern-pyrt -check -shot /tmp/lantern-chart.png
//
// 已配置 Key（环境变量优先，其次本次运行在设置页输入的内存）时，窗口用生产 Runner：
// grok，以及 search_docs、run_sql、run_python、export_data。没有 Key 时仍是演示模式。
// -check、-chart-demo、-pyrt-root 保持演示，给 CI 和截图用。
//
//	CGO_ENABLED=0 go run ./cmd/lantern -root /tmp/lantern-demo -import-kb -docs data
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/loveRyujin/lantern/core/pyrt"
	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/internal/seed"
	"github.com/loveRyujin/lantern/internal/ui"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

func main() {
	root := flag.String("root", "", "应用数据目录。空则用本机 Lantern 目录")
	check := flag.Bool("check", false, "打开窗口，自动提问，截到确认弹窗后暂缓并退出")
	shot := flag.String("shot", "", "和 -check 一起用，把结束时的窗口写成 PNG")
	pyRoot := flag.String("pyrt-root", "", "准备 Python 运行时的目录。设置后窗口演示场景 1 出图；环境检测读同一个目录，检测本身不安装")
	ollama := flag.String("ollama", "", "环境检测使用的 Ollama 根地址。空则 http://127.0.0.1:11434。只接受本机回环，不会拉起 Ollama")
	envShot := flag.String("env-shot", "", "打开设置页，等环境检测结束后写成 PNG 并退出")
	chartDemo := flag.Bool("chart-demo", false, "不准备 Python，窗口演示场景 1 的结构化图表；run_python 会报 Python 环境不可用")
	trace := flag.String("trace", "", "只读打印这次运行的轨迹后退出，不打开窗口")
	ws := flag.String("workspace", "", "和 -trace 一起用，运行所在的工作区")
	toolDelay := flag.Duration("demo-tool-delay", 0, "演示 export_data 批准后先等这么久再执行，用来验证工具执行中退出")
	importKB := flag.Bool("import-kb", false, "用本机 Ollama 把 -docs 下各工作区的《指标口径手册》导入该工作区 kb 后退出")
	docs := flag.String("docs", "data", "口径文档根目录。每个工作区一个子目录，里面是《指标口径手册.md》")
	flag.Parse()
	if *check && *envShot != "" {
		fmt.Fprintln(os.Stderr, "-env-shot 不能和 -check 一起用")
		os.Exit(2)
	}
	if *importKB && (*check || *envShot != "" || *trace != "") {
		fmt.Fprintln(os.Stderr, "-import-kb 不能和 -check、-env-shot、-trace 一起用")
		os.Exit(2)
	}
	if *importKB {
		if err := importMetricDocs(context.Background(), *root, *docs, *ollama); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *trace != "" {
		if err := ui.WriteTrace(context.Background(), os.Stdout, *root, *ws, *trace); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	opts := ui.Options{Root: *root, CheckShot: *shot, DemoToolDelay: *toolDelay, PyrtRoot: *pyRoot, EnvShot: *envShot}
	if *ollama != "" {
		opts.Env.OllamaBaseURL = *ollama
	}
	if *check {
		opts.CheckPrompt = "上个月营收是多少"
	}
	if *pyRoot != "" {
		rt, err := (pyrt.Config{Root: *pyRoot}).Ensure(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		opts.Python = &rt
	} else if *chartDemo {
		opts.Python = &pyrt.Runtime{}
	}
	if opts.Python != nil && *check {
		opts.CheckPrompt = session.ChartDemoPrompt
	}
	if err := ui.Run(opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func importMetricDocs(ctx context.Context, root, docs, ollama string) error {
	var (
		emb rag.Embedder
		err error
	)
	if ollama == "" {
		emb, err = rag.NewOllamaEmbedder()
	} else {
		emb, err = rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(ollama))
	}
	if err != nil {
		return err
	}
	imported, err := seed.ImportMetricDocs(ctx, root, docs, emb)
	if err != nil {
		return err
	}
	for _, doc := range imported {
		fmt.Printf("%s 导入 %d 个片段（%s）\n", doc.WorkspaceID, doc.Chunks, doc.DocID)
	}
	return nil
}
