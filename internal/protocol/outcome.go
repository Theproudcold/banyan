package protocol

import "strings"

func normalizeExit(status string, code *int, raw **int, reason *string) {
	if status != Failed && status != Cancelled {
		return
	}
	if status == Cancelled {
		*reason = "cancelled"
	} else if *reason == "" {
		*reason = "execution_error"
	}
	if *code == 0 {
		if *raw == nil {
			*raw = new(int)
		}
		*code = -1
	}
}

func (s *PipelineStepResult) NormalizeOutcome() {
	normalizeExit(s.Status, &s.ExitCode, &s.RawExitCode, &s.FailureReason)
}

// NormalizeOutcome also handles records sent by pre-classification workers.
func (r *JobResult) NormalizeOutcome() {
	if r.Status != Failed && r.Status != Cancelled {
		return
	}
	if r.Status == Failed && r.FailureReason == "" {
		msg := strings.ToLower(r.Summary)
		switch {
		case r.Plugin != nil:
			for _, rule := range []struct{ match, reason, hint string }{
				{"pagenavigationtimeouterror", "navigation_timeout", "检查目标可达性，可改为等待 DOM 就绪"},
				{"cors", "browser_cors", "检查页面来源和服务端跨域配置"},
				{"err_connection_refused", "connection_refused", "检查目标服务是否已监听对应端口"},
				{"stale ref", "stale_reference", "重新获取页面快照并选择当前元素"},
				{"intercepts pointer events", "element_obscured", "先处理遮挡目标的弹窗"},
				{"invalid locator", "invalid_locator", "检查定位器语法"},
				{"elementresolutionerror", "element_not_found", "检查当前页面和元素可见性"},
				{"timed out", "timeout", "检查插件状态及超时设置"},
			} {
				if strings.Contains(msg, rule.match) {
					r.FailureReason, r.RecoveryHint = rule.reason, rule.hint
					break
				}
			}
			if r.FailureReason == "" {
				r.FailureReason = "plugin_error"
			}
		case strings.Contains(msg, "timed out after ") || strings.Contains(msg, "context deadline exceeded"):
			r.FailureReason = "timeout"
		case strings.Contains(msg, "waitdelay expired before i/o complete"):
			r.FailureReason = "dangling_stdio"
			if r.RecoveryHint == "" {
				r.RecoveryHint = "子进程仍占用标准输出/错误句柄导致退出清理；若需启动常驻后台服务，请使用 async:true + workload:\"service\"（配合 health_port），或彻底重定向并脱离父进程组"
			}
		case strings.Contains(msg, "executable file not found") || strings.Contains(msg, "commandnotfoundexception"):
			r.FailureReason = "missing_tool"
		}
	}
	if r.Status == Failed {
		if r.FailureKind == "" {
			switch r.FailureReason {
			case "timeout", "navigation_timeout":
				r.FailureKind = FailureTimeout
			case "transport":
				r.FailureKind = FailureTransport
			case "dangling_stdio", "missing_tool", "plugin_error", "browser_cors",
				"connection_refused", "stale_reference", "element_obscured",
				"invalid_locator", "element_not_found":
				r.FailureKind = FailureExecError
			}
		}
		if r.FailureReason == "" {
			switch r.FailureKind {
			case FailureTimeout:
				r.FailureReason = "timeout"
			case FailureTransport:
				r.FailureReason = "transport"
			}
		}
	}
	normalizeExit(r.Status, &r.ExitCode, &r.RawExitCode, &r.FailureReason)
	for i := range r.Steps {
		r.Steps[i].NormalizeOutcome()
	}
}
