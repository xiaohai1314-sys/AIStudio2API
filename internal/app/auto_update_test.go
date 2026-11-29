package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// fakeUpdateSource 返回固定的更新状态并记录检查与安装次数
type fakeUpdateSource struct {
	status   api.UpdateStatus
	applyErr error
	checks   int
	applies  int
	// onApply 在安装时调用，模拟安装成功后重启结束 ctx
	onApply func()
}

func (f *fakeUpdateSource) UpdateStatus(context.Context, bool) (api.UpdateStatus, error) {
	f.checks++
	return f.status, nil
}

func (f *fakeUpdateSource) ApplyUpdate(context.Context) (api.UpdateStatus, error) {
	f.applies++
	if f.onApply != nil {
		f.onApply()
	}
	return f.status, f.applyErr
}

type autoUpdateLog struct {
	level   string
	message string
}

// newTestAutoUpdater 创建使用假时钟的自动更新循环：wait 推进时钟并记录每次等待
func newTestAutoUpdater(source updateSource, mode string, enabled *atomic.Bool, active func() int) (*autoUpdater, *time.Time, *[]time.Duration, *[]autoUpdateLog) {
	clock := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	waits := []time.Duration{}
	logs := []autoUpdateLog{}
	updater := &autoUpdater{
		updates: source, mode: mode, enabled: enabled.Load, active: active,
		logStage: func(level string, _ api.LogStage, message string, _ ...any) {
			logs = append(logs, autoUpdateLog{level, message})
		},
		now: func() time.Time { return clock },
		wait: func(ctx context.Context, d time.Duration) bool {
			waits = append(waits, d)
			clock = clock.Add(d)
			return ctx.Err() == nil
		},
	}
	return updater, &clock, &waits, &logs
}

func availableStatus(current, latest string) api.UpdateStatus {
	return api.UpdateStatus{Current: current, Latest: latest, Mode: "binary", Available: true}
}

// TestAutoUpdateModeGating 验证开发构建、容器与分发方管理的版本从不检查或安装，binary 才会安装
func TestAutoUpdateModeGating(t *testing.T) {
	for _, mode := range []string{"development", "container", "managed"} {
		var enabled atomic.Bool
		enabled.Store(true)
		source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.1.0")}
		updater, _, waits, logs := newTestAutoUpdater(source, mode, &enabled, func() int { return 0 })
		updater.run(context.Background())
		updater.step(context.Background())
		if source.checks != 0 || source.applies != 0 || len(*waits) != 0 {
			t.Fatalf("mode %s: checks=%d applies=%d waits=%v", mode, source.checks, source.applies, *waits)
		}
		if len(*logs) != 1 || (*logs)[0].message != "当前运行方式不支持自动更新" {
			t.Fatalf("mode %s: logs=%v", mode, *logs)
		}
	}
	var enabled atomic.Bool
	enabled.Store(true)
	source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.1.0")}
	updater, _, _, _ := newTestAutoUpdater(source, "binary", &enabled, func() int { return 0 })
	updater.interactive = true
	updater.step(context.Background())
	if source.checks != 0 || source.applies != 0 {
		t.Fatalf("interactive binary install: checks=%d applies=%d", source.checks, source.applies)
	}
	updater.interactive = false
	updater.step(context.Background())
	if source.checks != 1 || source.applies != 1 {
		t.Fatalf("binary: checks=%d applies=%d", source.checks, source.applies)
	}
}

// TestAutoUpdateCandidate 验证只安装语义版本更高的正式发行版本
func TestAutoUpdateCandidate(t *testing.T) {
	cases := []struct {
		name   string
		status api.UpdateStatus
		want   bool
	}{
		{"newer minor", availableStatus("v1.2.3", "v1.3.0"), true},
		{"newer patch", availableStatus("v1.2.3", "v1.2.4"), true},
		{"numeric not lexical", availableStatus("v1.9.0", "v1.10.0"), true},
		{"same version", availableStatus("v1.2.3", "v1.2.3"), false},
		{"older version", availableStatus("v1.3.0", "v1.2.9"), false},
		{"prerelease", availableStatus("v1.2.3", "v1.3.0-rc.1"), false},
		{"build metadata", availableStatus("v1.2.3", "v1.3.0+meta"), false},
		{"invalid latest", availableStatus("v1.2.3", "latest"), false},
		{"development current", availableStatus("(devel)", "v1.3.0"), false},
		{"not available", api.UpdateStatus{Current: "v1.2.3", Latest: "v1.3.0", Mode: "binary"}, false},
		{"updating", api.UpdateStatus{Current: "v1.2.3", Latest: "v1.3.0", Mode: "binary", Available: true, Updating: true}, false},
		{"container status", api.UpdateStatus{Current: "v1.2.3", Latest: "v1.3.0", Mode: "container", Available: true}, false},
	}
	var enabled atomic.Bool
	updater, _, _, _ := newTestAutoUpdater(&fakeUpdateSource{}, "binary", &enabled, func() int { return 0 })
	for _, item := range cases {
		if _, got := updater.candidate(item.status); got != item.want {
			t.Errorf("%s: candidate=%v, want %v", item.name, got, item.want)
		}
	}
}

// TestAutoUpdateWaitsForIdle 验证有进行中的请求时每 30 秒复查，空闲后才安装
func TestAutoUpdateWaitsForIdle(t *testing.T) {
	var enabled atomic.Bool
	enabled.Store(true)
	busy := 3
	source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.1.0")}
	updater, _, waits, _ := newTestAutoUpdater(source, "binary", &enabled, func() int {
		if busy > 0 {
			busy--
			return 2
		}
		return 0
	})
	source.onApply = func() {
		if busy != 0 {
			t.Fatal("installed while requests were active")
		}
	}
	updater.step(context.Background())
	if source.applies != 1 {
		t.Fatalf("applies=%d, want 1", source.applies)
	}
	if len(*waits) != 3 {
		t.Fatalf("waits=%v, want three idle polls", *waits)
	}
	for _, wait := range *waits {
		if wait != autoUpdateIdlePoll {
			t.Fatalf("idle poll = %s, want %s", wait, autoUpdateIdlePoll)
		}
	}
}

// TestAutoUpdateBusyTimeoutKeepsWaiting 验证持续繁忙超过 30 分钟时只提示一次并继续等待，不中断请求
func TestAutoUpdateBusyTimeoutKeepsWaiting(t *testing.T) {
	var enabled atomic.Bool
	enabled.Store(true)
	source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.1.0")}
	var clock *time.Time
	var start time.Time
	updater, clockRef, waits, logs := newTestAutoUpdater(source, "binary", &enabled, func() int {
		if clock.Sub(start) < 45*time.Minute {
			return 1
		}
		return 0
	})
	clock, start = clockRef, *clockRef
	updater.step(context.Background())
	if source.applies != 1 {
		t.Fatalf("applies=%d, want 1 once idle", source.applies)
	}
	if elapsed := clock.Sub(start); elapsed < 45*time.Minute {
		t.Fatalf("installed after %s while still busy", elapsed)
	}
	warnings := 0
	for _, entry := range *logs {
		if entry.level == "WARN" {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("busy warnings=%d, want 1: %v", warnings, *logs)
	}
	if last := (*waits)[len(*waits)-1]; last != autoUpdateBusyPoll {
		t.Fatalf("poll after busy timeout = %s, want %s", last, autoUpdateBusyPoll)
	}
}

// TestAutoUpdateDisabledWhileWaiting 验证等待空闲期间关闭 AUTO_UPDATE 立即放弃安装
func TestAutoUpdateDisabledWhileWaiting(t *testing.T) {
	var enabled atomic.Bool
	enabled.Store(true)
	source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.1.0")}
	polls := 0
	updater, _, _, _ := newTestAutoUpdater(source, "binary", &enabled, func() int {
		polls++
		if polls == 2 {
			enabled.Store(false)
		}
		return 1
	})
	updater.step(context.Background())
	if source.applies != 0 {
		t.Fatalf("applies=%d after AUTO_UPDATE was turned off", source.applies)
	}
}

// TestAutoUpdateRetryOncePerHour 验证同一版本安装失败后一小时内不再尝试，一小时后再试一次
func TestAutoUpdateRetryOncePerHour(t *testing.T) {
	var enabled atomic.Bool
	enabled.Store(true)
	source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.1.0"), applyErr: errors.New("下载失败")}
	updater, clock, _, logs := newTestAutoUpdater(source, "binary", &enabled, func() int { return 0 })
	ctx := context.Background()
	updater.step(ctx)
	if source.applies != 1 {
		t.Fatalf("applies=%d, want 1", source.applies)
	}
	if last := (*logs)[len(*logs)-1]; last.level != "ERROR" {
		t.Fatalf("failure not logged as ERROR: %v", *logs)
	}
	for range 59 {
		*clock = clock.Add(time.Minute)
		updater.step(ctx)
	}
	if source.applies != 1 {
		t.Fatalf("retried within an hour: applies=%d", source.applies)
	}
	// 失败的版本被新版本取代时不受上一版本的退避限制
	source.status = availableStatus("v1.0.0", "v1.1.1")
	updater.step(ctx)
	if source.applies != 2 {
		t.Fatalf("newer version blocked by previous failure: applies=%d", source.applies)
	}
	source.status = availableStatus("v1.0.0", "v1.1.0")
	*clock = clock.Add(time.Minute)
	updater.step(ctx)
	if source.applies != 3 {
		t.Fatalf("not retried after an hour: applies=%d", source.applies)
	}
}

// TestAutoUpdateRunStopsOnContext 验证循环只在开关开启时检查，并在 ctx 结束时退出
func TestAutoUpdateRunStopsOnContext(t *testing.T) {
	var enabled atomic.Bool
	source := &fakeUpdateSource{status: availableStatus("v1.0.0", "v1.0.0")}
	updater, _, waits, _ := newTestAutoUpdater(source, "binary", &enabled, func() int { return 0 })
	ctx, cancel := context.WithCancel(context.Background())
	wait := updater.wait
	updater.wait = func(ctx context.Context, d time.Duration) bool {
		switch len(*waits) {
		case 2:
			// 运行中开启 AUTO_UPDATE，下一轮立即生效，无需重启
			enabled.Store(true)
		case 4:
			cancel()
		}
		return wait(ctx, d)
	}
	done := make(chan struct{})
	go func() {
		updater.run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop after ctx was cancelled")
	}
	if (*waits)[0] != autoUpdateStartDelay {
		t.Fatalf("first wait = %s, want start delay %s", (*waits)[0], autoUpdateStartDelay)
	}
	if source.checks != 2 {
		t.Fatalf("checks=%d, want 2 (only after AUTO_UPDATE was enabled)", source.checks)
	}
}
