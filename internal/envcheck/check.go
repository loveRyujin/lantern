package envcheck

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/loveRyujin/lantern/core/errcode"
	"github.com/loveRyujin/lantern/core/pyrt"
	"github.com/loveRyujin/lantern/core/rag"
	"github.com/loveRyujin/lantern/core/sandbox"
)

const (
	// DefaultOllamaTimeout 是 Ollama 不响应时的检测上限。
	DefaultOllamaTimeout = 3 * time.Second
	// ProbeText 是发给 Ollama /api/embed 的固定探测文本，不接受用户输入。
	ProbeText = "lantern"
	// SandboxProbeCode 是沙箱自检执行的固定代码，不接受用户输入。
	SandboxProbeCode = "print('lantern-sandbox-ok')\n"
	// DefaultPyrtDir 是数据目录下的产品运行时根目录名。
	// 实际路径是 <数据目录>/pyrt，和 -pyrt-root 指向的是同一种 Root：其下是 pyenv/venv。
	DefaultPyrtDir = "pyrt"

	// 这两句和 pythonx 把错误交给模型时用的是同一句。设置页指引包含它们。
	pythonRuntimeGuidance    = "Python 环境不可用，请先显式准备运行环境"
	sandboxIsolationGuidance = "当前平台无法提供所需沙箱隔离"
	// searchDimensionGuidance 和 rag.searchFailure 对维度错误的 Message 相同。
	searchDimensionGuidance = "查询向量维度与索引不一致，无法检索"
	timeoutGuidance         = "检测超时"
)

// Item 是一项检测。
type Item string

const (
	ItemOllama  Item = "ollama"
	ItemPython  Item = "python"
	ItemSandbox Item = "sandbox"
)

// Status 是一项检测的结果。
type Status string

const (
	StatusReady       Status = "ready"
	StatusMissing     Status = "missing"
	StatusUnavailable Status = "unavailable"
	StatusError       Status = "error"
	StatusBlocked     Status = "blocked"
)

// Label 返回界面上的状态。
func (s Status) Label() string {
	switch s {
	case StatusReady:
		return "就绪"
	case StatusMissing:
		return "缺失"
	case StatusUnavailable:
		return "不可用"
	case StatusBlocked:
		return "被 Python 阻塞"
	default:
		return "检测出错"
	}
}

// Finding 是一项检测的结果。Guidance 给界面，Detail 是生产函数返回的错误原文。
type Finding struct {
	Item       Item
	Status     Status
	Code       string
	Reason     string
	StatusText string
	Guidance   string
	Detail     string
	CheckedAt  time.Time
}

// Report 是一次三项检测。
type Report struct {
	Ollama  Finding
	Python  Finding
	Sandbox Finding
}

// List 按 Ollama、Python、沙箱的顺序返回三项。
func (r Report) List() []Finding {
	return []Finding{r.Ollama, r.Python, r.Sandbox}
}

// NeedsAttention 报告是否有未就绪项。检测尚未完成时由调用方另行显示。
func (r Report) NeedsAttention() bool {
	for _, f := range r.List() {
		if f.Status != StatusReady {
			return true
		}
	}
	return false
}

// Config 是一次检测的输入。零值使用本机回环 Ollama、3 秒超时，以及调用方给的 PyrtRoot。
type Config struct {
	// PyrtRoot 是产品运行时根目录，和 -pyrt-root 相同。空则 Python 项无法读取 venv。
	PyrtRoot string
	// Python 非空时只探测这个解释器，和 pyrt.Config.Python 一样。
	Python string
	// SearchPaths 传给 pyrt。nil 表示默认路径。
	SearchPaths []string
	// OllamaBaseURL 空则用 rag.DefaultOllamaBaseURL。只接受本机回环。
	OllamaBaseURL string
	// OllamaTimeout 空则用 DefaultOllamaTimeout。
	OllamaTimeout time.Duration
	// SandboxTemp 是沙箱临时目录。空则由生产 Runner 自己选择。
	SandboxTemp string
}

// PrepareCommand 是显式准备 Python 运行时的命令。检测不会执行它。
func PrepareCommand(root string) string {
	if strings.TrimSpace(root) == "" {
		root = "<数据目录>/" + DefaultPyrtDir
	}
	return "go run ./cmd/lantern -pyrt-root " + strconv.Quote(root)
}

// DataPyrtRoot 是未传 -pyrt-root 时的产品根目录：<数据目录>/pyrt。
func DataPyrtRoot(dataRoot string) string {
	return filepath.Join(dataRoot, DefaultPyrtDir)
}

// Check 依次检测 Ollama、Python 和沙箱。缺项写在 Report 里。
// 只有 ctx 被取消或 cfg 无法使用时才返回 error。
func Check(ctx context.Context, cfg Config) (Report, error) {
	if ctx == nil {
		return Report{}, errors.New("envcheck: ctx 不能为 nil")
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	ollama, err := checkOllama(ctx, cfg)
	if err != nil {
		return Report{}, err
	}
	py, rt, err := checkPython(ctx, cfg)
	if err != nil {
		return Report{}, err
	}
	box, err := checkSandbox(ctx, cfg, py, rt)
	if err != nil {
		return Report{}, err
	}
	return Report{Ollama: ollama, Python: py, Sandbox: box}, nil
}

// Interrupted 是检测没跑完时的三项结果，例如进程正在退出。
func Interrupted(err error) Report {
	if err == nil {
		err = errors.New("envcheck: 检测中断")
	}
	now := time.Now()
	one := func(item Item) Finding {
		return Finding{
			Item: item, Status: StatusError, Reason: "canceled",
			StatusText: StatusError.Label(), Guidance: err.Error(), Detail: err.Error(), CheckedAt: now,
		}
	}
	return Report{Ollama: one(ItemOllama), Python: one(ItemPython), Sandbox: one(ItemSandbox)}
}

func checkOllama(ctx context.Context, cfg Config) (Finding, error) {
	base := strings.TrimSpace(cfg.OllamaBaseURL)
	if base == "" {
		base = rag.DefaultOllamaBaseURL
	}
	if err := loopbackOnly(base); err != nil {
		return ollamaFinding(StatusError, "", "", err.Error(), err.Error()), nil
	}
	emb, err := rag.NewOllamaEmbedder(rag.WithOllamaBaseURL(base), rag.WithOllamaDim(rag.DefaultOllamaDim))
	if err != nil {
		return ollamaFinding(StatusError, "", "", err.Error(), err.Error()), nil
	}
	timeout := cfg.OllamaTimeout
	if timeout <= 0 {
		timeout = DefaultOllamaTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	vecs, err := emb.Embed(cctx, []string{ProbeText})
	if err == nil {
		if len(vecs) != 1 || len(vecs[0]) != rag.DefaultOllamaDim {
			got := 0
			if len(vecs) == 1 {
				got = len(vecs[0])
			}
			err = &rag.DimensionError{Got: got, Want: rag.DefaultOllamaDim}
		} else {
			return Finding{
				Item: ItemOllama, Status: StatusReady, StatusText: StatusReady.Label(),
				Guidance:  fmt.Sprintf("Ollama 上的 bge-m3 可用，返回 %d 维。", rag.DefaultOllamaDim),
				CheckedAt: time.Now(),
			}, nil
		}
	}
	if parentDone(ctx, err) {
		return Finding{}, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ollamaFinding(StatusError, "timeout", "", timeoutGuidance, timeoutGuidance), nil
	}
	var dim *rag.DimensionError
	if errors.As(err, &dim) || errors.Is(err, rag.ErrDimension) {
		text := err.Error()
		if dim != nil && dim.Error() != "" {
			text = dim.Error()
		}
		return ollamaFinding(StatusUnavailable, "dimension", "", text+"\n"+searchDimensionGuidance, text), nil
	}
	var unavailable *rag.EmbedderUnavailableError
	if errors.As(err, &unavailable) {
		status := StatusUnavailable
		switch unavailable.Reason {
		case rag.EmbedderUnreachable, rag.EmbedderModelMissing:
			status = StatusMissing
		}
		return ollamaFinding(status, unavailable.Reason, string(errcode.EmbeddingUnavailable), unavailable.Guidance, unavailable.Error()), nil
	}
	return ollamaFinding(StatusError, "", "", err.Error(), err.Error()), nil
}

func ollamaFinding(status Status, reason, code, guidance, detail string) Finding {
	return Finding{
		Item: ItemOllama, Status: status, Reason: reason, Code: code,
		StatusText: statusLine(status, reason), Guidance: guidance, Detail: detail, CheckedAt: time.Now(),
	}
}

func checkPython(ctx context.Context, cfg Config) (Finding, *pyrt.Runtime, error) {
	py := pyrt.Config{Root: cfg.PyrtRoot, Python: cfg.Python, SearchPaths: cfg.SearchPaths}
	if _, err := py.Detect(ctx); err != nil {
		if parentDone(ctx, err) {
			return Finding{}, nil, ctx.Err()
		}
		return pythonFinding(err, cfg.PyrtRoot), nil, nil
	}
	rt, err := py.ReadPrepared(ctx)
	if err != nil {
		if parentDone(ctx, err) {
			return Finding{}, nil, ctx.Err()
		}
		return pythonFinding(err, cfg.PyrtRoot), nil, nil
	}
	if err := pyrt.ValidatePrepared(ctx, rt); err != nil {
		if parentDone(ctx, err) {
			return Finding{}, nil, ctx.Err()
		}
		return pythonFinding(err, cfg.PyrtRoot), nil, nil
	}
	return Finding{
		Item: ItemPython, Status: StatusReady, StatusText: StatusReady.Label(),
		Guidance:  fmt.Sprintf("Python %s 已准备。", rt.Base.Version),
		CheckedAt: time.Now(),
	}, &rt, nil
}

func pythonFinding(err error, root string) Finding {
	status, reason := classifyPython(err)
	code := ""
	if c, ok := errcode.CodeOf(err); ok {
		code = string(c)
	}
	guidance := err.Error()
	if code == string(errcode.RuntimeUnavailable) || errors.Is(err, pyrt.ErrUnavailable) {
		guidance = pythonRuntimeGuidance + "\n" + err.Error() + "\n" + PrepareCommand(root)
	} else if strings.TrimSpace(root) != "" {
		guidance = err.Error() + "\n" + PrepareCommand(root)
	}
	return Finding{
		Item: ItemPython, Status: status, Reason: reason, Code: code,
		StatusText: statusLine(status, reason), Guidance: guidance, Detail: err.Error(), CheckedAt: time.Now(),
	}
}

func classifyPython(err error) (Status, string) {
	var path *pyrt.PathError
	if errors.As(err, &path) {
		return StatusUnavailable, "path"
	}
	var unavailable *pyrt.UnavailableError
	if !errors.As(err, &unavailable) || unavailable == nil {
		return StatusError, ""
	}
	switch unavailable.Op {
	case "detect":
		return StatusMissing, "detect"
	case "version":
		return StatusMissing, "version"
	case "prepared":
		if strings.Contains(unavailable.Detail, "venv 未准备") {
			return StatusMissing, "venv"
		}
		return StatusUnavailable, "marker"
	default:
		return StatusUnavailable, unavailable.Op
	}
}

func checkSandbox(ctx context.Context, cfg Config, py Finding, rt *pyrt.Runtime) (Finding, error) {
	if py.Status != StatusReady || rt == nil {
		return Finding{
			Item: ItemSandbox, Status: StatusBlocked, Reason: "python",
			StatusText: StatusBlocked.Label(),
			Guidance:   "被 Python 阻塞。Python 未就绪，没有运行沙箱自检。",
			CheckedAt:  time.Now(),
		}, nil
	}
	release, err := pyrt.AcquirePrepared(ctx, *rt)
	if err != nil {
		if parentDone(ctx, err) {
			return Finding{}, ctx.Err()
		}
		return sandboxFinding(err), nil
	}
	defer release()
	box := sandbox.New(sandbox.Config{TempRoot: cfg.SandboxTemp})
	result, err := box.Run(ctx, sandbox.Spec{
		Code: SandboxProbeCode,
		Runtime: sandbox.Runtime{
			Python: rt.Python,
			PyRoot: rt.Base.Stdlib,
			Venv:   rt.Venv,
		},
		Limits: sandbox.Limits{CPU: 5 * time.Second, Wall: 15 * time.Second},
	})
	if err != nil {
		if parentDone(ctx, err) {
			return Finding{}, ctx.Err()
		}
		return sandboxFinding(err), nil
	}
	if strings.TrimSpace(result.Stdout) != "lantern-sandbox-ok" {
		detail := strings.TrimSpace(result.Stdout)
		return Finding{
			Item: ItemSandbox, Status: StatusUnavailable, Reason: "probe",
			StatusText: statusLine(StatusUnavailable, "probe"),
			Guidance:   "沙箱自检没有打印预期结果。",
			Detail:     detail, CheckedAt: time.Now(),
		}, nil
	}
	return Finding{
		Item: ItemSandbox, Status: StatusReady, StatusText: StatusReady.Label(),
		Guidance: "沙箱自检通过。", CheckedAt: time.Now(),
	}, nil
}

func sandboxFinding(err error) Finding {
	if errors.Is(err, sandbox.ErrUnsupported) {
		return Finding{
			Item: ItemSandbox, Status: StatusUnavailable, Reason: "unsupported",
			Code: string(errcode.SandboxUnavailable), StatusText: statusLine(StatusUnavailable, "unsupported"),
			Guidance: sandboxIsolationGuidance + "\n" + err.Error(), Detail: err.Error(), CheckedAt: time.Now(),
		}
	}
	code, ok := errcode.CodeOf(err)
	status := StatusError
	reason := ""
	guidance := err.Error()
	if ok {
		switch code {
		case errcode.SandboxUnavailable:
			status, reason = StatusUnavailable, "sandbox"
			guidance = sandboxIsolationGuidance + "\n" + err.Error()
		case errcode.RuntimeUnavailable:
			status, reason = StatusUnavailable, "runtime"
			guidance = pythonRuntimeGuidance + "\n" + err.Error()
		case errcode.Timeout:
			status, reason = StatusError, "timeout"
			guidance = timeoutGuidance + "\n" + err.Error()
		default:
			status = StatusUnavailable
			guidance = err.Error()
		}
	}
	codeText := ""
	if ok {
		codeText = string(code)
	}
	return Finding{
		Item: ItemSandbox, Status: status, Reason: reason, Code: codeText,
		StatusText: statusLine(status, reason), Guidance: guidance, Detail: err.Error(), CheckedAt: time.Now(),
	}
}

func statusLine(status Status, reason string) string {
	label := status.Label()
	extra := map[string]string{
		"unreachable":   "连不上",
		"model_missing": "缺少模型",
		"bad_response":  "响应不可用",
		"upstream":      "服务异常",
		"dimension":     "维度不符",
		"timeout":       "检测超时",
		"detect":        "没有解释器",
		"version":       "版本过低",
		"venv":          "运行时未准备",
		"marker":        "标记不符",
		"path":          "路径非法",
		"unsupported":   "本平台不可用",
		"sandbox":       "沙箱不可用",
		"runtime":       "运行时不可用",
		"probe":         "自检输出不符",
	}[reason]
	if extra == "" {
		return label
	}
	return label + " · " + extra
}

func parentDone(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

func loopbackOnly(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("envcheck: Ollama 地址不合法")
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return errors.New("envcheck: 环境检测只连接本机回环上的 Ollama")
	}
	if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
		return errors.New("envcheck: 环境检测只连接本机回环上的 Ollama")
	}
	return nil
}
