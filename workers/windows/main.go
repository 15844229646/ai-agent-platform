// Package main 是 Windows Agent Worker 的入口。
//
// 第三阶段实现。本文件当前只做启动自检与明确的「未实现」退出，
// 不伪造任何注册、领取或执行行为。
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// version 由构建时 -ldflags 覆盖。
var version = "0.1.0-dev"

func main() {
	fmt.Printf("agent-worker %s\n", version)
	fmt.Println("状态：第三阶段实现，当前为骨架。")
	fmt.Println()

	report, err := selfCheck()
	fmt.Println(report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动自检失败：%v\n", err)
		os.Exit(1)
	}

	fmt.Println()
	fmt.Println("自检通过。Worker 的注册、心跳、任务领取与执行将在第三阶段实现。")
	fmt.Println("设计说明见 docs/agent-design.md。")
}

// selfCheck 验证本机是否具备执行前提，返回可读报告。
//
// 注意 opencode models 的已知行为（v2.2.5 实测）：
// 进程刚启动时首次调用可能返回 0 行或行数偏少（模型列表缓存尚未加载完成），
// 连续调用会逐步稳定到完整列表。所以这里必须重试，不能一次调用就判定不可用。
func selfCheck() (string, error) {
	var report strings.Builder

	versionOutput, err := runCommand("opencode", "--version")
	if err != nil {
		return report.String(), fmt.Errorf("无法执行 opencode --version：%w（请确认 opencode 已安装并在 PATH 中）", err)
	}
	openCodeVersion := firstNonEmptyLine(versionOutput)
	report.WriteString(fmt.Sprintf("opencode 版本：%s\n", openCodeVersion))

	modelLines, modelErr := listModelsWithRetry(4, 700*time.Millisecond)
	report.WriteString(fmt.Sprintf("可用模型数量：%d\n", len(modelLines)))
	if modelErr != nil {
		return report.String(), modelErr
	}

	report.WriteString("前 3 个模型：\n")
	for index, modelName := range modelLines {
		if index >= 3 {
			break
		}
		report.WriteString("  - " + modelName + "\n")
	}
	return report.String(), nil
}

// listModelsWithRetry 反复调用 opencode models，直到拿到非空列表或次数用尽。
func listModelsWithRetry(maxAttempts int, delay time.Duration) ([]string, error) {
	var lastLineCount int
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		output, err := runCommand("opencode", "models")
		if err != nil {
			return nil, fmt.Errorf("无法执行 opencode models：%w", err)
		}
		modelLines := nonEmptyLines(output)
		lastLineCount = len(modelLines)
		// 完整列表是 100 行以上；低于阈值说明缓存没加载完，继续重试。
		if lastLineCount > 10 {
			return modelLines, nil
		}
		if attempt < maxAttempts {
			time.Sleep(delay)
		}
	}
	return nil, fmt.Errorf(
		"opencode models 连续 %d 次返回不足 10 行（最后一次 %d 行），无法确定可用模型列表",
		maxAttempts, lastLineCount,
	)
}

// runCommand 执行外部命令并把 stdout/stderr 合并返回。
// 显式给出空的 stdin：stdin 为 nil 时子进程拿到的是无效句柄，opencode 会提前退出。
func runCommand(name string, arguments ...string) (string, error) {
	command := exec.Command(name, arguments...)
	command.Stdin = strings.NewReader("")

	var outputBuffer bytes.Buffer
	command.Stdout = &outputBuffer
	command.Stderr = &outputBuffer

	if err := command.Run(); err != nil {
		return outputBuffer.String(), err
	}
	return outputBuffer.String(), nil
}

func nonEmptyLines(content string) []string {
	trimmedLines := make([]string, 0, 32)
	for _, line := range strings.Split(content, "\n") {
		cleaned := strings.TrimSpace(line)
		if cleaned != "" {
			trimmedLines = append(trimmedLines, cleaned)
		}
	}
	return trimmedLines
}

func firstNonEmptyLine(content string) string {
	lines := nonEmptyLines(content)
	if len(lines) == 0 {
		return "(未返回版本号)"
	}
	return lines[0]
}
