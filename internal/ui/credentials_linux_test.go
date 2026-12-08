//go:build linux && amd64

package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loveRyujin/lantern/core/agent"
	"github.com/loveRyujin/lantern/core/pyrt"
	"github.com/loveRyujin/lantern/core/workspace"
	"github.com/loveRyujin/lantern/internal/ui/session"
)

// 工作目录本身不能列（Landlock 对 cwd 返回 EACCES）。
// 能看的目录是 OUTPUT_DIR、INPUT_DIR、TMPDIR；列不到的目录记成不可用，不能让整次执行失败。
const sandboxEnvCode = `import os, csv
out = os.environ["OUTPUT_DIR"]
path = out + "/env.csv"

def entries(directory):
    try:
        return sorted(os.listdir(directory))
    except OSError as exc:
        return ["<unavailable errno=" + str(getattr(exc, "errno", "")) + ">"]

with open(path, "w", newline="") as handle:
    writer = csv.writer(handle)
    writer.writerow(["kind", "name", "value"])
    for key in sorted(os.environ):
        writer.writerow(["env", key, os.environ[key]])
    seen = []
    for directory in (out, os.environ.get("INPUT_DIR", ""), os.environ.get("TMPDIR", ""), "."):
        if not directory or directory in seen:
            continue
        seen.append(directory)
        for name in entries(directory):
            writer.writerow(["file", directory + "/" + name, ""])
print("lantern-env-dumped")
`

// TestCredentialSandboxDoesNotSeeKey 在真实 Agent loop 里跑生产 run_python。
// 沙箱代码把环境和能看到的文件写进 env.csv。Key 只应出现在回环上游的 Authorization。
func TestCredentialSandboxDoesNotSeeKey(t *testing.T) {
	if os.Getenv("SANDBOX_REAL_PACKAGES") != "1" {
		t.Skip("真实 run_python 需要 SANDBOX_REAL_PACKAGES=1；默认测试不安装运行时")
	}
	clearKeyEnv(t)
	secret := "lkc2-sandbox-0123456789abcdef"
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	rt, err := (pyrt.Config{Root: t.TempDir()}).Ensure(ctx)
	if err != nil {
		t.Fatalf("需要已准备的 Python 运行时：%v", err)
	}
	up := newUpstream(t)
	raw, err := json.Marshal(map[string]string{"code": sandboxEnvCode})
	if err != nil {
		t.Fatal(err)
	}
	up.replyTool("run_python", string(raw), "py-env")
	book := unsupportedBook()
	if err := book.Save(secret); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	h, err := workspace.Create(ctx, root, "星禾")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	an := &session.Analysis{Runtime: rt}
	lr := &session.LoopRunner{
		Root:        root,
		Waiter:      session.NewWaiter(),
		NewProvider: (GrokFactory{Book: book, BaseURL: up.url}).New,
		Analysis:    an,
		Config:      agent.Config{StepTimeout: 45 * time.Second, TotalTimeout: 90 * time.Second},
	}
	res, askErr := runCredAskWait(t, lr, nil, "run-sandbox", "看看沙箱环境", false, 3*time.Minute)
	if askErr != nil || res.RunState != "completed" || up.calls() != 2 {
		t.Fatalf("state=%s err=%v calls=%d", res.RunState, askErr, up.calls())
	}
	up.assertAllBearer(t, secret)
	var sawMarker bool
	for _, body := range up.bodies() {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatal("上游请求正文含有 Key")
		}
		if bytes.Contains(body, []byte("lantern-env-dumped")) {
			sawMarker = true
		}
	}
	if !sawMarker {
		t.Fatal("模型没有看到沙箱打印的标记")
	}
	charts, ok := an.Charts("星禾", "run-sandbox")
	if !ok || len(charts.Failures) != 0 {
		t.Fatalf("运行记录 failures=%d ok=%v 失败=%s", len(charts.Failures), ok, formatPythonFailures(charts.Failures))
	}
	var artifactID string
	for _, ch := range charts.Charts {
		if ch.Name == "env.csv" {
			artifactID = ch.ArtifactID
		}
	}
	if artifactID == "" {
		t.Fatal("没有 env.csv 产物")
	}
	art, err := an.CopyArtifact("星禾", "run-sandbox", artifactID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(art.Data, []byte(secret)) {
		t.Fatal("沙箱产物含有 Key")
	}
	if !bytes.Contains(art.Data, []byte("env")) || !bytes.Contains(art.Data, []byte("kind")) || !bytes.Contains(art.Data, []byte("file")) {
		t.Fatal("产物里没有环境清单或文件列表")
	}
	assertNoSecret(t, root, secret)
}

func formatPythonFailures(failures []session.PythonFailure) string {
	if len(failures) == 0 {
		return ""
	}
	parts := make([]string, len(failures))
	for i, f := range failures {
		parts[i] = f.CallID + " code=" + f.Code + " message=" + f.Message
	}
	return strings.Join(parts, " | ")
}
