// watchtower 巡检命令：读取集成注册表，按周期探测各服务健康状态，
// 连续失败达到阈值时向 platoon 重派工作包，并把每轮结果原子写入状态文件。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/medivhc/watchtower-go/internal/loop"
	"github.com/medivhc/watchtower-go/internal/platoon"
	"github.com/medivhc/watchtower-go/internal/probe"
	"github.com/medivhc/watchtower-go/internal/registry"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "watchtower: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("watchtower", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `用法: watchtower [选项]

巡检闭环：按 interval 探测注册表中每个服务的 health，连续 fail-threshold 次失败后
POST platoon 的 /api/redispatch，并把结果写入 state 文件、stdout 输出 JSON 行。

选项:
`)
		fs.PrintDefaults()
	}

	defaultRegistry := os.Getenv("WATCHTOWER_REGISTRY")
	if defaultRegistry == "" {
		defaultRegistry = "docs/integration-registry.md"
	}
	registryPath := fs.String("registry", defaultRegistry, "集成注册表 Markdown 路径（env WATCHTOWER_REGISTRY）")
	interval := fs.Duration("interval", 30*time.Second, "巡检周期")
	failThreshold := fs.Int("fail-threshold", 2, "连续失败多少次判定异常")
	platoonURL := fs.String("platoon-url", "http://127.0.0.1:8080", "platoon 基础地址")
	statePath := fs.String("state", "watchtower-state.json", "状态回写 JSON 文件（原子写）")
	once := fs.Bool("once", false, "只巡检一轮后退出（演示/CI 用）")
	probeTimeout := fs.Duration("probe-timeout", 5*time.Second, "单次健康探测超时")
	retries := fs.Int("retry", 2, "重派失败后的重试次数（总尝试次数 = retry + 1）")
	retryBackoff := fs.Duration("retry-backoff", 500*time.Millisecond, "首次重试退避（线性递增）")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("未知参数: %v", fs.Args())
	}
	if *interval <= 0 {
		return fmt.Errorf("-interval 必须大于 0")
	}
	if *failThreshold < 1 {
		return fmt.Errorf("-fail-threshold 必须 >= 1")
	}
	if *probeTimeout <= 0 {
		return fmt.Errorf("-probe-timeout 必须大于 0")
	}
	if *retries < 0 {
		return fmt.Errorf("-retry 不能为负")
	}
	if *statePath == "" {
		return fmt.Errorf("-state 不能为空")
	}

	logger := log.New(os.Stderr, "watchtower: ", log.LstdFlags|log.LUTC)

	reg, err := registry.Load(*registryPath)
	if err != nil {
		return err
	}

	token := os.Getenv("PLATOON_TOKEN")
	dispatcher := platoon.New(
		*platoonURL,
		token,
		&http.Client{Timeout: 15 * time.Second},
		*retries+1,
		*retryBackoff,
	)

	watcher, err := loop.New(loop.Options{
		Services:      reg.Services,
		FailThreshold: *failThreshold,
		Interval:      *interval,
		Prober:        probe.New(*probeTimeout),
		Dispatcher:    dispatcher,
		StatePath:     *statePath,
		Out:           os.Stdout,
		Logger:        logger,
	})
	if err != nil {
		return err
	}

	logger.Printf("注册表 %s：%d 个服务；interval=%s fail-threshold=%d platoon=%s state=%s token=%t",
		reg.Source, len(reg.Services), *interval, *failThreshold, *platoonURL, *statePath, token != "")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		round, err := watcher.RunOnce(ctx)
		if err != nil {
			return err
		}
		logger.Printf("第 %d 轮完成：%d 个服务，耗时 %dms", round.Round, len(round.Results), round.DurationMS)
		return nil
	}

	return watcher.Run(ctx)
}
