package ui

import (
	"fmt"
	"time"

	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func failureLabel(s string) string {
	switch s {
	case "timeout":
		return "执行超时"
	case "navigation_timeout":
		return "页面导航超时"
	case "missing_tool":
		return "缺少工具"
	case "execution_error":
		return "执行错误"
	case "connection_refused":
		return "连接被拒绝"
	case "invalid_locator":
		return "定位器无效"
	case "element_obscured":
		return "元素被遮挡"
	case "element_not_found":
		return "未找到元素"
	case "browser_cors":
		return "跨域访问受限"
	case "stale_reference":
		return "元素引用过期"
	case "plugin_error":
		return "插件错误"
	case "cancelled":
		return "已取消"
	case "transport":
		return "链路中断"
	case "dangling_stdio":
		return "子进程句柄未释放"
	}
	return s
}

func (a *App) healthPanel(c *native.Context, rows []protocol.HealthRow) {
	if len(rows) == 0 {
		return
	}
	subheading(c, "任务健康")
	muted(c, "按保留的终态任务统计，失败率和耗时不含取消任务")
	native.Row(c).FillWidth().Gap(theme.Space2).Wrap().Children(func() {
		for i, name := range []string{"总览", "设备注册", "工具", "项目"} {
			if secondary(c, name, a.cluster.healthTab == i) {
				a.cluster.healthTab = i
				a.cluster.healthLimit = 0
			}
		}
	})
	group := []string{"all", "node", "tool", "project"}[a.cluster.healthTab]
	count := 0
	for _, row := range rows {
		if row.Group != group {
			continue
		}
		count++
		if count > 5+a.cluster.healthLimit {
			if secondary(c, "显示更多", false) {
				a.cluster.healthLimit += 10
			}
			break
		}
		card(c.Key(group + row.Name)).FillWidth().MinWidth(0).Gap(theme.Space1).Children(func() {
			subheading(c, row.Name)
			muted(c, fmt.Sprintf("共 %d 次 · 失败 %d · 超时 %d · 取消 %d", row.Total, row.Failed, row.Timeouts, row.Cancelled))
			if n := row.Total - row.Cancelled; n > 0 {
				muted(c, fmt.Sprintf("失败率 %.1f%% · 超时率 %.1f%%", 100*float64(row.Failed)/float64(n), 100*float64(row.Timeouts)/float64(n)))
				muted(c, fmt.Sprintf("耗时 P50 %s · P95 %s", time.Duration(row.P50MS)*time.Millisecond, time.Duration(row.P95MS)*time.Millisecond))
			}
			if row.MainFailure != "" {
				muted(c, "主要失败原因  "+failureLabel(row.MainFailure))
			}
		})
	}
}
