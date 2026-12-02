package handler

import (
	"regexp"
	"strings"
)

var execStartupPath = regexp.MustCompile(`(?i)\bexec (/[a-z0-9_./-]{1,200}):`)

func summarizeContainerStartupFailure(output string) string {
	for _, line := range strings.Split(output, "\n") {
		lower := strings.ToLower(line)
		entry := "容器启动入口"
		if match := execStartupPath.FindStringSubmatch(line); len(match) == 2 {
			entry += "（" + match[1] + "）"
		}
		switch {
		case strings.Contains(lower, "exec format error"):
			return entry + "无法执行。请检查脚本格式、解释器或镜像架构（exec format error）。"
		case strings.Contains(lower, "unable to access jarfile"):
			return "启动命令找不到可读取的 JAR 文件。请检查构建产物和镜像中的文件路径。"
		case strings.Contains(lower, "modulenotfounderror:") || strings.Contains(lower, "err_module_not_found") || strings.Contains(lower, "cannot find module"):
			return "应用启动缺少运行依赖。请检查依赖清单和镜像构建步骤。"
		case strings.Contains(lower, "syntaxerror:") || strings.Contains(lower, "syntax error:"):
			return "应用启动时发现语法错误。定位文件和行号请查看本次部署日志。"
		case strings.Contains(lower, "permission denied") && strings.Contains(lower, "exec"):
			return entry + "没有执行权限。请检查运行用户和镜像中的文件权限。"
		case strings.Contains(lower, "no such file or directory") && execStartupPath.MatchString(line):
			return entry + "找不到文件或解释器。请检查镜像内路径和脚本的换行格式。"
		}
	}
	return ""
}

func archivedStartupOutput(log string) string {
	const marker = "\n[Container logs]\n"
	start := strings.LastIndex(log, marker)
	if start < 0 {
		return ""
	}
	return strings.TrimSpace(log[start+len(marker):])
}

func deliveryFailureSummary(attemptError, log string) string {
	if summary := summarizeContainerStartupFailure(archivedStartupOutput(log)); summary != "" {
		return summary
	}
	const marker = "\n[Deployment]\n"
	if start := strings.LastIndex(log, marker); start >= 0 {
		detail, _, _ := strings.Cut(log[start+len(marker):], "\n[Container logs]")
		if summary := summarizeContainerStartupFailure(detail); summary != "" {
			return summary
		}
	}
	return attemptError
}
