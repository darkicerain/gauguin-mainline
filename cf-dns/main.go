package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// 退出码约定：0 成功；1 运行/网络错误；2 参数或配置错误。
const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

func main() {
	logger := log.New(os.Stdout, "", log.LstdFlags|log.Lmsgprefix)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	args, err := normalizeArgs(os.Args[1:])
	if err != nil {
		logger.Printf("参数错误: %v", err)
		printUsage(os.Stderr)
		os.Exit(exitUsage)
	}

	if err := runCLI(ctx, args, logger); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		logger.Printf("错误: %v", err)
		if isUsageError(err) {
			os.Exit(exitUsage)
		}
		os.Exit(exitRuntime)
	}
}

// normalizeArgs 兼容旧用法：直接 `ddns -config x` 等价于 `ddns daemon -config x`。
func normalizeArgs(args []string) ([]string, error) {
	if len(args) == 0 {
		return []string{"daemon"}, nil
	}
	first := strings.ToLower(args[0])
	switch {
	case first == "-h" || first == "--help" || first == "-help":
		return []string{"help"}, nil
	case first == "-v" || first == "--version":
		return []string{"version"}, nil
	case strings.HasPrefix(first, "-"):
		return append([]string{"daemon"}, args...), nil
	}
	return args, nil
}

// isUsageError 把参数/配置类错误与运行时错误区分开，便于脚本判断。
func isUsageError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, marker := range []string{"配置校验失败", "未知子命令", "需要", "不支持的", "未指定 zone"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return errors.Is(err, flag.ErrHelp)
}

func printUsage(w *os.File) {
	w.WriteString(usageText)
}
