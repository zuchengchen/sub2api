package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestContentModerationStopEndsBackgroundGoroutines(t *testing.T) {
	svc := NewContentModerationService(&contentModerationRuntimeSettingRepo{}, &contentModerationTestRepo{}, nil, nil, nil, nil, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	require.True(t, svc.launchContentModerationShadowReview(func() {
		close(started)
		<-release
	}))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shadow review did not start")
	}
	done := stopInBackground(svc, 2)
	select {
	case <-svc.stopCh:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup goroutine was not signaled")
	}
	require.False(t, svc.launchContentModerationShadowReview(func() {}))
	select {
	case <-done:
		t.Fatal("Stop returned while shadow review was running")
	default:
	}
	unblock()
	requireStopReturns(t, done, "service with a shadow review")
	require.Zero(t, svc.secondLayerShadowInFlight.Load())
	require.EqualValues(t, 1, svc.secondLayerShadowCompleted.Load())
	requireStopReturns(t, stopInBackground(&ContentModerationService{}, 2), "zero-value service")
}

func TestContentModerationStopWaitsForRuntimeSnapshotRefresh(t *testing.T) {
	settings := &contentModerationRuntimeSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: runtimeCacheTestConfig(t, "blocked"),
	}}
	svc := runtimeCacheTestService(settings, time.Nanosecond)
	input := runtimeCacheTestInput("blocked")
	if _, err := svc.Check(context.Background(), input); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseRefresh := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseRefresh) // 失败提前退出时也放行，不留下卡住的刷新
	settings.blockNextMultiple(started, release)
	// Windows 单调时钟步进约 0.5ms，反复调用直到快照过期、触发后台刷新。
	deadline := time.Now().Add(5 * time.Second)
	for refreshing := false; !refreshing; {
		if time.Now().After(deadline) {
			t.Fatal("the snapshot refresh did not start")
		}
		_, _ = svc.Check(context.Background(), input)
		select {
		case <-started:
			refreshing = true
		case <-time.After(time.Millisecond):
		}
	}

	done := stopInBackground(svc, 1)
	select {
	case <-done:
		t.Fatal("Stop returned while a runtime snapshot refresh was still running")
	case <-time.After(200 * time.Millisecond):
	}
	releaseRefresh()
	requireStopReturns(t, done, "service with an in-flight refresh")
}

// stopInBackground 在后台调用 times 次 Stop，全部返回后关闭返回的通道。
func stopInBackground(svc *ContentModerationService, times int) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		for range times {
			svc.Stop()
		}
		close(done)
	}()
	return done
}

func requireStopReturns(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Stop did not return within 5s on a %s", what)
	}
}
