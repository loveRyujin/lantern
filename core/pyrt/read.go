package pyrt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ReadPrepared 从 Root 读出已经准备好的 Runtime。
// 只读准备标记和基础解释器的元数据，不创建目录，不安装，不修复，不清理残留，
// 也不调用 Ensure。标记缺失、哈希对不上或解释器对不上时返回 runtime_unavailable。
// 读到 Runtime 之后，要交给沙箱执行仍须 AcquirePrepared；本函数不持有租约。
func (c Config) ReadPrepared(ctx context.Context) (Runtime, error) {
	if err := ctx.Err(); err != nil {
		return Runtime{}, err
	}
	if strings.TrimSpace(c.Root) == "" {
		return Runtime{}, errors.New("pyrt: Root 为空")
	}
	root, err := filepath.Abs(c.Root)
	if err != nil {
		return Runtime{}, err
	}
	venv := filepath.Join(root, "pyenv", "venv")
	markerPath := filepath.Join(venv, markerName)
	body, err := readPreparedRegular(markerPath, 8<<10)
	if err != nil {
		if os.IsNotExist(err) {
			return Runtime{}, unavailable("prepared", markerPath, "venv 未准备")
		}
		return Runtime{}, unavailable("prepared", markerPath, err.Error())
	}
	lockHash, basePath, versionText, ok := parseMarker(string(body))
	if !ok {
		return Runtime{}, unavailable("prepared", markerPath, "准备标记无法解析")
	}
	sum := sha256.Sum256(requirementsLock)
	if lockHash != hex.EncodeToString(sum[:]) {
		return Runtime{}, unavailable("prepared", markerPath, "准备标记与当前锁定文件不符")
	}
	want, err := parseVersionToken(versionText)
	if err != nil {
		return Runtime{}, unavailable("prepared", markerPath, err.Error())
	}
	base, err := inspect(ctx, basePath)
	if err != nil {
		return Runtime{}, err
	}
	if base.Version != want {
		return Runtime{}, unavailable("prepared", markerPath, "准备标记的版本与基础解释器不一致")
	}
	return Runtime{Base: base, Venv: venv, Python: venvPython(venv)}, nil
}
