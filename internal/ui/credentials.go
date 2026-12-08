package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/loveRyujin/lantern/core/llm"
)

const (
	// 当前生效来源。和 grok 的取 Key 顺序一致：环境变量优先于本次运行的内存。
	sourceEnv    = "env"
	sourceMemory = "memory"
	sourceNone   = "none"

	labelSourceEnv    = "环境变量生效"
	labelSourceMemory = "本次运行内存生效"
	labelSourceNone   = "未配置"

	secretProbeTimeout = 3 * time.Second
)

// 草稿默认（§9.2 #10，尚未有正式 Issue 签字）：
// 凭据来自环境变量，加上界面里的内存输入，不落盘。
// 这里只探测 mygo.Secrets 是否可用，不调用 Set 或 Delete。

var errSecretProbeTimeout = errors.New("确认系统凭据库超时")

// CredentialBook 保存本次运行的内存 Key，并报告 grok 实际会用的来源。
// 内存 Key 在进程退出后消失。它不写入磁盘、日志或系统凭据库。
type CredentialBook struct {
	mu       sync.Mutex
	probe    func() error
	lookup   func(string) (string, bool)
	memory   string
	hasMem   bool
	probed   bool
	ready    bool
	probeErr error
	notice   string
}

// NewCredentialBook 构造凭据本。probe 为空时用 mygo.Secrets.Get 做只读探测。
// probe 不得返回密钥字节。返回 nil 表示凭据库这次可以访问（包括还没有保存过 Key）。
func NewCredentialBook(probe func() error) *CredentialBook {
	if probe == nil {
		probe = probeMygoSecrets
	}
	return &CredentialBook{probe: probe, lookup: os.LookupEnv}
}

// CredentialStatus 是设置页要画的状态。任何字段都不含密钥值。
type CredentialStatus struct {
	Probed      bool
	Available   bool
	Unsupported bool
	Source      string
	SourceLabel string
	EnvName     string
	HasMemory   bool
	Notice      string
	// Guidance 与缺少 Key 时模型错误里的那一句相同。
	Guidance string
	// Detail 是当前探测结果下的降级说明。
	Detail string
	// Extra 是来源上的补充，例如环境变量优先于内存。
	Extra string
}

// Status 返回当前展示状态。环境变量每次现读，不缓存 Key。
func (b *CredentialBook) Status() CredentialStatus {
	if b == nil {
		return CredentialStatus{Source: sourceNone, SourceLabel: labelSourceNone, Guidance: llm.MissingAPIKeyMessage}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.statusLocked()
}

func (b *CredentialBook) statusLocked() CredentialStatus {
	st := CredentialStatus{
		Probed:      b.probed,
		Available:   b.ready,
		Unsupported: b.probed && !b.ready && errors.Is(b.probeErr, errors.ErrUnsupported),
		HasMemory:   b.hasMem,
		Notice:      b.notice,
		Guidance:    llm.MissingAPIKeyMessage,
		Detail:      b.detailLocked(),
	}
	name, err := llm.EnvAPIKeyName(b.lookup)
	switch {
	case name != "":
		st.Source = sourceEnv
		st.SourceLabel = labelSourceEnv
		st.EnvName = name
		if err != nil {
			st.Extra = "环境变量里的 Key 含有非法字符，调用会失败，不会改用内存里的 Key。"
		} else if b.hasMem {
			st.Extra = "内存里也有一份。环境变量优先，和 grok 的取 Key 顺序一致。"
		}
	case b.hasMem:
		st.Source = sourceMemory
		st.SourceLabel = labelSourceMemory
	default:
		st.Source = sourceNone
		st.SourceLabel = labelSourceNone
	}
	return st
}

func (b *CredentialBook) detailLocked() string {
	switch {
	case !b.probed:
		return "正在确认系统凭据库。可以先输入，Key 只留在本次运行的内存里，不写磁盘。"
	case b.ready:
		return "系统凭据库这次可以访问。草稿默认仍不把 Key 写入 mygo.Secrets：凭据来自环境变量，或本次运行在界面里输入的内存。密钥不写磁盘、不进日志、不进仓库。点重新检测可再次确认。"
	case errors.Is(b.probeErr, errors.ErrUnsupported):
		return "系统凭据库不可用（没有 libsecret、会话总线或 Secret Service，错误是 ErrUnsupported）。草稿默认：凭据来自环境变量，加上界面里的内存输入。密钥不写磁盘、不进日志、不进仓库。关闭应用后内存中的 Key 消失。"
	default:
		return "暂时无法确认系统凭据库。草稿默认仍用环境变量或本次运行的内存输入。密钥不写磁盘、不进日志、不进仓库。"
	}
}

// Configured 表示 grok 现在能拿到 Key：环境变量优先，否则是本次运行的内存。
func (b *CredentialBook) Configured() bool {
	st := b.Status()
	return st.Source == sourceEnv || st.Source == sourceMemory
}

// Guidance 是设置页和缺少 Key 的对话共用的说明。
func (b *CredentialBook) Guidance() string {
	st := b.Status()
	return st.Guidance + "\n" + st.Detail
}

// ProbeError 是最近一次探测的错误。可用或尚未探测时为 nil。不要把 Error() 写进日志以外的界面，如果它将来可能带上存储返回的原文。
func (b *CredentialBook) ProbeError() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.probeErr
}

// Save 把 Key 留在本次运行的内存里。空值、首尾空白、非法字符和超长都不写入，也不截断。
func (b *CredentialBook) Save(raw string) error {
	if b == nil {
		return errors.New("ui: 没有凭据本")
	}
	if err := validateKey(raw); err != nil {
		b.mu.Lock()
		b.notice = err.Error()
		b.mu.Unlock()
		return err
	}
	b.mu.Lock()
	b.memory = raw
	b.hasMem = true
	b.notice = "已记在本次运行的内存中。界面不回显，也不写入磁盘。"
	b.mu.Unlock()
	return nil
}

// Clear 丢掉内存中的 Key。已经交给某次运行的副本不受影响。
func (b *CredentialBook) Clear() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasMem {
		b.notice = "内存里没有 Key。"
		return
	}
	b.memory = ""
	b.hasMem = false
	b.notice = "已从本次运行的内存中清除。"
}

func validateKey(raw string) error {
	switch {
	case raw == "":
		return errors.New("请输入 API Key。没有写入。")
	case raw != strings.TrimSpace(raw):
		return errors.New("API Key 首尾有空白，没有写入，也没有去掉空白后保存。")
	case strings.ContainsAny(raw, "\r\n\x00"):
		return errors.New("API Key 含有非法字符，没有写入。")
	case len(raw) > mygo.MaxSecretSize:
		return fmt.Errorf("API Key 超过 %d 字节，没有写入，也没有截断。", mygo.MaxSecretSize)
	default:
		return nil
	}
}

func (b *CredentialBook) probeOnce() (bool, error) {
	b.mu.Lock()
	probe := b.probe
	b.mu.Unlock()
	if probe == nil {
		probe = probeMygoSecrets
	}
	ch := make(chan error, 1)
	go func() { ch <- probe() }()
	var err error
	select {
	case err = <-ch:
	case <-time.After(secretProbeTimeout):
		err = errSecretProbeTimeout
	}
	return err == nil, err
}

func (b *CredentialBook) noteProbe(available bool, err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probed = true
	b.ready = available
	b.probeErr = err
}

// snapshot 在一次运行开始时复制内存 Key。之后的替换或清除不影响这次运行。
func (b *CredentialBook) snapshot() memorySecret {
	if b == nil {
		return memorySecret{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasMem {
		return memorySecret{}
	}
	return memorySecret{key: b.memory, ok: true}
}

// memorySecret 是某一次运行开始时的内存 Key。它实现 llm.SecretStore。
type memorySecret struct {
	key string
	ok  bool
}

func (m memorySecret) Get(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if name != llm.DefaultSecretName || !m.ok {
		return "", llm.ErrSecretNotFound
	}
	return m.key, nil
}

// GrokFactory 用本凭据本构造 grok。取 Key 的顺序仍是环境变量优先，其次本次运行的内存。
type GrokFactory struct {
	Book    *CredentialBook
	BaseURL string
	Client  *http.Client
}

// New 实现 session.LoopRunner 的 NewProvider。runID 不进入密钥。
func (f GrokFactory) New(runID string) llm.Provider {
	_ = runID
	opts := []llm.GrokOption{llm.WithSecrets(f.Book.snapshot())}
	if strings.TrimSpace(f.BaseURL) != "" {
		opts = append(opts, llm.WithBaseURL(f.BaseURL))
	}
	if f.Client != nil {
		opts = append(opts, llm.WithHTTPClient(f.Client))
	}
	return llm.NewGrok(opts...)
}

// probeMygoSecrets 只读探测。读到的字节立即清掉，不作为生效 Key，也不写日志。
func probeMygoSecrets() error {
	buf, err := mygo.Secrets.Get(llm.DefaultSecretName)
	for i := range buf {
		buf[i] = 0
	}
	if err == nil || errors.Is(err, mygo.ErrSecretNotFound) {
		return nil
	}
	return err
}
