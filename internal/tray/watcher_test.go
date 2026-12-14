package tray

import (
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// TestWatchWatcherSignal 验证 watcher 上线及崩溃重启都会触发重注册通知。
//
// 在真实桌面会话里 org.kde.StatusNotifierWatcher 已被占用，本测试自动跳过；
// 需要隔离会话运行：
//
//	dbus-run-session -- go test -run TestWatchWatcherSignal -v ./internal/tray
func TestWatchWatcherSignal(t *testing.T) {
	up, stop, err := WatchWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	reply, err := conn.RequestName(watcherName, dbus.NameFlagDoNotQueue)
	if err != nil {
		conn.Close()
		t.Fatal(err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		conn.Close()
		t.Skip("watcher 已由桌面占用：请在 dbus-run-session 中运行本测试")
	}

	waitUp := func(what string) {
		t.Helper()
		select {
		case <-up:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s 未触发重注册通知", what)
		}
	}
	waitUp("watcher 首次上线")

	// 模拟 watcher 崩溃后由新进程重新占名（NameOwnerChanged 再来一次）。
	if _, err := conn.ReleaseName(watcherName); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	conn2, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if reply, err := conn2.RequestName(watcherName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("重新占名失败: reply=%v err=%v", reply, err)
	}
	waitUp("watcher 重启")
}
