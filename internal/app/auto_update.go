package app

import (
	"context"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// autoUpdateStartDelay 是服务就绪后第一次检查自动更新前的等待，避开启动期间的账户预热与 Worker 启动
const autoUpdateStartDelay = 90 * time.Second

// autoUpdatePollInterval 是自动更新循环读取开关与更新状态的间隔；
// 更新状态由 selfUpdater 按 releaseCheckInterval 缓存并遵守限流恢复时刻与失败重查间隔，循环本身不会更频繁地访问 GitHub
const autoUpdatePollInterval = time.Minute

// autoUpdateIdlePoll 是发现新版本后检查服务是否空闲的间隔
const autoUpdateIdlePoll = 30 * time.Second

// autoUpdateBusyTimeout 是持续繁忙多久后记录一次提示；之后仍不中断进行中的请求，改为 autoUpdateBusyPoll 更密地捕捉空闲间隙
const autoUpdateBusyTimeout = 30 * time.Minute

// autoUpdateBusyPoll 是持续繁忙超过 autoUpdateBusyTimeout 后检查空闲的间隔
const autoUpdateBusyPoll = 5 * time.Second

// autoUpdateFailureBackoff 是同一版本自动安装失败后再次尝试前的最短间隔
const autoUpdateFailureBackoff = time.Hour

// autoUpdateStage 是自动更新日志的阶段名
const autoUpdateStage = "自动更新"

// updateSource 是自动更新循环依赖的更新器能力，selfUpdater 实现它
type updateSource interface {
	UpdateStatus(ctx context.Context, refresh bool) (api.UpdateStatus, error)
	ApplyUpdate(ctx context.Context) (api.UpdateStatus, error)
}

// autoUpdater 在 AUTO_UPDATE 开启且运行方式为 binary 时，于服务空闲时自动安装新的正式发行版本
type autoUpdater struct {
	updates updateSource
	mode    string
	// interactive 表示安装需要用户在场确认（Linux deb 的 pkexec 管理员认证），这种安装不自动进行
	interactive bool
	// enabled 返回当前 AUTO_UPDATE 取值，保存配置后立即反映新值
	enabled func() bool
	// active 返回进行中的 API 请求数
	active   func() int
	logStage func(level string, stage api.LogStage, message string, attrs ...any)
	now      func() time.Time
	// wait 等待 d 或 ctx 结束，ctx 结束时返回 false
	wait func(ctx context.Context, d time.Duration) bool

	mu sync.Mutex
	// failedAt 记录各版本最近一次自动安装失败的时刻
	failedAt map[string]time.Time
	// notified 是已记录过“发现新版本”的版本，避免每次轮询重复记录
	notified string
}

// newAutoUpdater 创建按 selfUpdater 运行方式工作的自动更新循环
func newAutoUpdater(updater *selfUpdater, enabled func() bool, active func() int) *autoUpdater {
	return &autoUpdater{
		updates: updater, mode: updater.mode, interactive: platformInteractiveInstall(), enabled: enabled, active: active,
		logStage: func(level string, stage api.LogStage, message string, attrs ...any) {
			updater.requests.logStage("service", level, stage, message, attrs...)
		},
	}
}

func (a *autoUpdater) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *autoUpdater) sleep(ctx context.Context, d time.Duration) bool {
	if a.wait != nil {
		return a.wait(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// supported 表示当前运行方式可以自动更新：只有可无人值守原地替换的 binary，开发构建、容器、分发方管理的版本与需要管理员认证的 deb 安装从不自动更新
func (a *autoUpdater) supported() bool {
	return a.mode == "binary" && !a.interactive
}

// run 运行自动更新循环直到 ctx 结束；不支持的运行方式立即返回
func (a *autoUpdater) run(ctx context.Context) {
	if !a.supported() {
		if a.enabled() {
			a.logStage("INFO", api.LogStage{Name: autoUpdateStage}, "当前运行方式不支持自动更新", "mode", a.mode)
		}
		return
	}
	if !a.sleep(ctx, autoUpdateStartDelay) {
		return
	}
	for {
		if a.enabled() {
			a.step(ctx)
		}
		if !a.sleep(ctx, autoUpdatePollInterval) {
			return
		}
	}
}

// step 读取一次更新状态，有可安装的新版本时等待空闲后安装
func (a *autoUpdater) step(ctx context.Context) {
	if !a.supported() {
		return
	}
	status, err := a.updates.UpdateStatus(ctx, false)
	if err != nil || ctx.Err() != nil {
		return
	}
	version, ok := a.candidate(status)
	if !ok {
		return
	}
	if a.notified != version {
		a.notified = version
		a.logStage("INFO", api.LogStage{Name: autoUpdateStage, Step: 1, Steps: 2}, "发现新版本，等待服务空闲后安装", "current", status.Current, "version", version)
	}
	if !a.waitIdle(ctx) {
		return
	}
	a.logStage("INFO", api.LogStage{Name: autoUpdateStage, Step: 2, Steps: 2}, "服务空闲，开始安装新版本", "version", version)
	if _, err := a.updates.ApplyUpdate(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		if a.failedAt == nil {
			a.failedAt = make(map[string]time.Time)
		}
		a.failedAt[version] = a.currentTime()
		a.mu.Unlock()
		a.logStage("ERROR", api.LogStage{Name: autoUpdateStage, State: "failed"}, "自动更新失败，1 小时后再试", "version", version, "error", err)
	}
}

// candidate 判断 status 是否给出了可以自动安装的版本：正式发行版、语义版本高于当前版本、不在更新中且最近一小时内没有安装失败
func (a *autoUpdater) candidate(status api.UpdateStatus) (string, bool) {
	if status.Mode != "binary" {
		return "", false
	}
	if status.Updating || !status.Available {
		return "", false
	}
	latest := status.Latest
	if !semver.IsValid(latest) || semver.Prerelease(latest) != "" || semver.Build(latest) != "" {
		return "", false
	}
	if !semver.IsValid(status.Current) || semver.Compare(latest, status.Current) <= 0 {
		return "", false
	}
	a.mu.Lock()
	failedAt, failed := a.failedAt[latest]
	a.mu.Unlock()
	if failed && a.currentTime().Sub(failedAt) < autoUpdateFailureBackoff {
		return "", false
	}
	return latest, true
}

// waitIdle 等到没有进行中的 API 请求时返回 true；期间 AUTO_UPDATE 被关闭或 ctx 结束时返回 false。
// 持续繁忙超过 autoUpdateBusyTimeout 时只记录一次提示并继续等待，从不为了更新中断进行中的请求
func (a *autoUpdater) waitIdle(ctx context.Context) bool {
	deadline := a.currentTime().Add(autoUpdateBusyTimeout)
	poll, warned := autoUpdateIdlePoll, false
	for {
		if ctx.Err() != nil || !a.enabled() {
			return false
		}
		active := a.active()
		if active == 0 {
			return true
		}
		if !warned && !a.currentTime().Before(deadline) {
			warned, poll = true, autoUpdateBusyPoll
			a.logStage("WARN", api.LogStage{Name: autoUpdateStage}, "服务持续繁忙超过 30 分钟，继续等待空闲后再安装", "requests", active)
		}
		if !a.sleep(ctx, poll) {
			return false
		}
	}
}
