package ui

import (
	"errors"
	"strings"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"github.com/loveRyujin/lantern/internal/envcheck"
)

var errSettingsShot = errors.New("ui: 环境检测没有在 30s 内结束")

func (s *shell) envSnapshot() (envcheck.Report, bool, bool) {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	return s.envReport, s.envReady, s.envRunning
}

func (s *shell) envHint() string {
	report, ready, running := s.envSnapshot()
	if !ready {
		if running {
			return "正在检测环境"
		}
		return ""
	}
	if report.NeedsAttention() {
		return "环境有缺项，打开设置"
	}
	return ""
}

// startEnvCheck 在启动扫描之后后台检测一次。窗口不等结果。
// 已经有一轮在跑时忽略，避免叠两次沙箱自检。
func (s *shell) startEnvCheck() {
	s.envMu.Lock()
	if s.envRunning {
		s.envMu.Unlock()
		return
	}
	s.envRunning = true
	cfg := s.envCfg
	s.envMu.Unlock()
	s.mu.Lock()
	if s.win != nil {
		s.win.Invalidate()
	}
	s.mu.Unlock()
	go func() {
		report, err := envcheck.Check(s.ctx, cfg)
		apply := func() {
			s.envMu.Lock()
			s.envRunning = false
			if err != nil {
				if !s.envReady {
					s.envReport = envcheck.Interrupted(err)
					s.envReady = true
				}
			} else {
				s.envReport = report
				s.envReady = true
			}
			s.envMu.Unlock()
		}
		// 窗口可能在检测期间才创建。只在锁里读指针，避免和 WhenReady 的赋值竞态。
		s.mu.Lock()
		win := s.win
		s.mu.Unlock()
		if win == nil {
			s.onUI(apply)
			return
		}
		done := make(chan struct{})
		win.Update(func() {
			apply()
			win.Invalidate()
			close(done)
		})
		select {
		case <-done:
		case <-s.ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}()
}

func (s *shell) settingsView(c *mygoui.Context) {
	t := c.Theme()
	report, ready, running := s.envSnapshot()
	mygoui.Column(c).Grow(1).HeightPercent(100).Children(func() {
		mygoui.Row(c).Padding(12, 16).Gap(8).AlignItems(mygoui.Center).Children(func() {
			mygoui.Text(c, "设置").Bold()
			mygoui.Spacer(c)
			if mygoui.Button(c, "返回对话").Clicked() {
				s.settingsOpen = false
			}
		})
		mygoui.Scroll(c).Grow(1).Padding(12, 16).Children(func() {
			mygoui.Column(c).Gap(14).Children(func() {
				switch {
				case !ready && running:
					mygoui.Text(c, "正在检测环境。窗口可以继续输入，检测结束后这里会更新。").TextColor(t.TextMuted)
				case running:
					mygoui.Text(c, "正在重新检测。").TextColor(t.TextMuted)
				}
				if ready {
					for _, item := range report.List() {
						s.envItem(c, item)
					}
				}
				label := "重新检测"
				if running {
					label = "正在检测"
				}
				if mygoui.Button(c, label).Disabled(running).Clicked() {
					s.startEnvCheck()
				}
				mygoui.Text(c, "凭据").Bold()
				mygoui.Text(c, "API Key 由后续设置接入，这里不保存密钥。").TextColor(t.TextMuted)
			})
		})
	})
}

func (s *shell) envItem(c *mygoui.Context, item envcheck.Finding) {
	t := c.Theme()
	mygoui.Column(c).Gap(4).Children(func() {
		mygoui.Text(c, itemTitle(item.Item)).Bold()
		mygoui.Text(c, item.StatusText)
		if item.Code != "" {
			mygoui.Text(c, item.Code).TextColor(t.TextMuted)
		}
		for _, line := range strings.Split(item.Guidance, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			mygoui.Text(c, line)
		}
		if !item.CheckedAt.IsZero() {
			mygoui.Text(c, "检测于 "+item.CheckedAt.Format(time.RFC3339)).TextColor(t.TextMuted)
		}
	})
}

func itemTitle(item envcheck.Item) string {
	switch item {
	case envcheck.ItemOllama:
		return "Ollama"
	case envcheck.ItemPython:
		return "Python"
	case envcheck.ItemSandbox:
		return "沙箱"
	default:
		return string(item)
	}
}

// captureSettings 等后台检测结束，打开设置页并截图。给本机冒烟留窗口证据，不是自检实现。
func (s *shell) captureSettings(path string) error {
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var ready bool
		if err := s.deliver(func() {
			_, ready, _ = s.envSnapshot()
		}); err != nil {
			return err
		}
		if ready {
			break
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-deadline.C:
			return errSettingsShot
		case <-tick.C:
		}
	}
	if err := s.deliver(func() {
		s.closeTrace()
		s.settingsOpen = true
		if s.win != nil {
			s.win.Invalidate()
		}
	}); err != nil {
		return err
	}
	s.shot = path
	return s.saveShot()
}
