package monitor

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/loveyu/kde-dbus-notifications-events/config"
)

const (
	dbusNotifyInterface = "org.freedesktop.Notifications"
	dbusNotifyPath      = "/org/freedesktop/Notifications"
	memberActionInvoked = "ActionInvoked"
	memberClosed        = "NotificationClosed"
	memberNotify        = "Notify"

	maxBackoff      = 30 * time.Second
	pendingMaxSize  = 200
	pendingEntryTTL = 30 * time.Second
)

// Run is the main monitor loop. It reconnects to D-Bus with exponential backoff
// and re-listens when the context deadline is reached (1-hour cycle).
func Run(ctx context.Context, cfg *config.Config, logger *config.Logger) error {
	tracker := newIDTracker(cfg.StatusDir, logger)
	backoff := time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		conn, err := connectSession(ctx, logger)
		if err != nil {
			return err
		}

		logger.Info("D-Bus Session Bus 连接成功")
		backoff = time.Second // reset on successful connection

		// Start optional Notify-method monitor on a separate connection.
		notifyCtx, notifyCancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runNotifyMonitor(notifyCtx, cfg, logger, tracker)
		}()

		err = listenSignals(ctx, conn, cfg, logger, tracker)
		notifyCancel()
		conn.Close()
		wg.Wait()

		if ctx.Err() != nil {
			return ctx.Err()
		}

		// --once: listenSignals returns nil after first event; exit cleanly.
		if cfg.Once && err == nil {
			return nil
		}

		logger.Warn(fmt.Sprintf("D-Bus监听中断: %v，%v后重连", err, backoff))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			backoff = backoff * 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// connectSession connects to the session bus with exponential backoff.
func connectSession(ctx context.Context, logger *config.Logger) (*dbus.Conn, error) {
	backoff := time.Second
	for {
		conn, err := dbus.ConnectSessionBus()
		if err == nil {
			return conn, nil
		}
		logger.Warn(fmt.Sprintf("D-Bus连接失败: %v，%v后重试", err, backoff))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
			backoff = backoff * 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// listenSignals subscribes to ActionInvoked and NotificationClosed signals.
func listenSignals(ctx context.Context, conn *dbus.Conn, cfg *config.Config, logger *config.Logger, tracker *idTracker) error {
	for _, member := range []string{memberActionInvoked, memberClosed} {
		call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0,
			fmt.Sprintf("type='signal',interface='%s',member='%s'", dbusNotifyInterface, member))
		if call.Err != nil {
			return fmt.Errorf("AddMatch %s 失败: %w", member, call.Err)
		}
	}

	sigCh := make(chan *dbus.Signal, 256)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	logger.Info(fmt.Sprintf("开始监听信号: %s, %s", memberActionInvoked, memberClosed))

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sig, ok := <-sigCh:
			if !ok {
				return fmt.Errorf("信号通道已关闭")
			}
			if sig == nil {
				continue
			}
			dispatched := dispatchSignal(sig, cfg, logger, tracker)
			if dispatched && cfg.Once {
				return nil
			}
		}
	}
}

// dispatchSignal processes a received D-Bus signal and returns true if handled.
func dispatchSignal(sig *dbus.Signal, cfg *config.Config, logger *config.Logger, tracker *idTracker) bool {
	ts := float64(time.Now().UnixNano()) / 1e9

	switch sig.Name {
	case dbusNotifyInterface + "." + memberActionInvoked:
		if len(sig.Body) < 2 {
			return false
		}
		notifyID, ok1 := sig.Body[0].(uint32)
		actionKey, ok2 := sig.Body[1].(string)
		if !ok1 || !ok2 {
			return false
		}
		handleActionInvoked(notifyID, actionKey, ts, cfg, logger)
		return true

	case dbusNotifyInterface + "." + memberClosed:
		if len(sig.Body) < 2 {
			return false
		}
		notifyID, ok1 := sig.Body[0].(uint32)
		reason, ok2 := sig.Body[1].(uint32)
		if !ok1 || !ok2 {
			return false
		}
		handleNotificationClosed(notifyID, reason, ts, cfg, logger, tracker)
		return true
	}
	return false
}

// pendingKey uniquely identifies an in-flight Notify call.
// Short-lived clients (e.g. notify-send, gdbus) reuse the same low serial numbers
// across connections, so sender must be part of the key to avoid collisions.
type pendingKey struct {
	sender string
	serial uint32
}

// callInfo stores all parameters from a pending Notify method call,
// keyed by (sender, serial) so we can correlate the method return (which carries
// the assigned notify ID) with the original call parameters.
//
// Notify(app_name, replaces_id, app_icon, summary, body, actions, hints, expire_timeout)
type callInfo struct {
	sender        string
	appName       string
	replaceId     uint32
	appIcon       string
	summary       string   // notification title
	body          string   // notification message text
	actions       []string // flat pairs: [key1, label1, key2, label2, ...]
	expireTimeout int32    // ms; -1 = server default, 0 = never expire
	createdAt     time.Time
}

// runNotifyMonitor uses BecomeMonitor on a separate connection to capture
// Notify method calls and correlate their return value (the assigned notify ID).
// It reconnects on transient failures; if BecomeMonitor is not permitted it logs
// a warning and returns.
func runNotifyMonitor(ctx context.Context, cfg *config.Config, logger *config.Logger, tracker *idTracker) {
	backoff := time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		permitted, connected, err := runNotifyMonitorOnce(ctx, cfg, logger, tracker)
		if !permitted || ctx.Err() != nil {
			return
		}
		if connected {
			backoff = time.Second
		}

		if err != nil {
			logger.Warn(fmt.Sprintf("Notify监控中断: %v，%v后重连", err, backoff))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			backoff = backoff * 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// runNotifyMonitorOnce runs a single BecomeMonitor session.
// Returns permitted=false when BecomeMonitor itself is rejected by bus policy,
// and connected=true once monitoring was active so the caller can reset backoff.
func runNotifyMonitorOnce(ctx context.Context, cfg *config.Config, logger *config.Logger, tracker *idTracker) (bool, bool, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return true, false, fmt.Errorf("D-Bus连接失败: %w", err)
	}
	defer conn.Close()

	// Filter method_return/error to the notifications service owner so unrelated
	// session-bus RPC traffic cannot flood monCh and cause silent drops in godbus.
	rules := []string{
		fmt.Sprintf("type='method_call',interface='%s',member='%s'", dbusNotifyInterface, memberNotify),
		fmt.Sprintf("type='method_return',sender='%s'", dbusNotifyInterface),
		fmt.Sprintf("type='error',sender='%s'", dbusNotifyInterface),
	}

	if err := conn.BusObject().Call(
		"org.freedesktop.DBus.Monitoring.BecomeMonitor", 0,
		rules, uint32(0),
	).Err; err != nil {
		logger.Warn(fmt.Sprintf("无法启用Notify监控(BecomeMonitor): %v，跳过通知创建捕获", err))
		return false, false, nil
	}
	logger.Info("Notify方法监控已启用（捕获通知创建事件）")

	monCh := make(chan *dbus.Message, 1024)
	conn.Eavesdrop(monCh)

	pending := make(map[pendingKey]callInfo)

	for {
		select {
		case <-ctx.Done():
			return true, true, ctx.Err()
		case msg, ok := <-monCh:
			if !ok || msg == nil {
				return true, true, fmt.Errorf("Notify监控通道已关闭")
			}
			processMonitorMessage(msg, pending, cfg, logger, tracker)
		}
	}
}

func processMonitorMessage(msg *dbus.Message, pending map[pendingKey]callInfo, cfg *config.Config, logger *config.Logger, tracker *idTracker) {
	// Close any SCM_RIGHTS file descriptors received via BecomeMonitor so the
	// daemon never leaks pidfds or other Unix FDs across long uptimes.
	defer closeMessageFDs(msg)

	switch msg.Type {
	case dbus.TypeMethodCall:
		iface, _ := msg.Headers[dbus.FieldInterface].Value().(string)
		member, _ := msg.Headers[dbus.FieldMember].Value().(string)
		if iface != dbusNotifyInterface || member != memberNotify {
			return
		}
		sender, _ := msg.Headers[dbus.FieldSender].Value().(string)
		serial := msg.Serial()
		if sender == "" || serial == 0 {
			return
		}

		now := time.Now()
		ci := callInfo{sender: sender, createdAt: now}
		// Notify(app_name string, replaces_id uint32, app_icon string,
		//        summary string, body string, actions []string,
		//        hints map[string]Variant, expire_timeout int32)
		if len(msg.Body) >= 5 {
			ci.appName, _ = msg.Body[0].(string)
			ci.replaceId, _ = msg.Body[1].(uint32)
			ci.appIcon, _ = msg.Body[2].(string)
			ci.summary, _ = msg.Body[3].(string)
			ci.body, _ = msg.Body[4].(string)
		}
		if len(msg.Body) >= 6 {
			ci.actions = toStringSlice(msg.Body[5])
		}
		if len(msg.Body) >= 8 {
			ci.expireTimeout, _ = msg.Body[7].(int32)
		}

		// Guard against unbounded growth in-place (prune stale entries first).
		if len(pending) >= pendingMaxSize {
			prunePending(pending, now, logger)
		}
		pending[pendingKey{sender: sender, serial: serial}] = ci
		logger.Debug(fmt.Sprintf("Notify方法调用: serial=%d, sender=%s, app=%q, summary=%q",
			serial, sender, ci.appName, ci.summary))

	case dbus.TypeMethodReply:
		replySerial, _ := msg.Headers[dbus.FieldReplySerial].Value().(uint32)
		dest, _ := msg.Headers[dbus.FieldDestination].Value().(string)
		key := pendingKey{sender: dest, serial: replySerial}
		pc, ok := pending[key]
		if !ok {
			return
		}
		delete(pending, key)
		if len(msg.Body) == 0 {
			return
		}
		notifyID, ok := msg.Body[0].(uint32)
		if !ok || notifyID == 0 {
			return
		}
		ts := float64(time.Now().UnixNano()) / 1e9
		handleNotifyCreated(notifyID, ts, pc, cfg, logger, tracker)

	case dbus.TypeError:
		replySerial, _ := msg.Headers[dbus.FieldReplySerial].Value().(uint32)
		dest, _ := msg.Headers[dbus.FieldDestination].Value().(string)
		key := pendingKey{sender: dest, serial: replySerial}
		if _, ok := pending[key]; ok {
			delete(pending, key)
			logger.Debug(fmt.Sprintf("Notify调用返回错误，清理pending: serial=%d, dest=%s", replySerial, dest))
		}
	}
}

// prunePending evicts expired in-flight entries in-place, clearing the map only
// if it still exceeds pendingMaxSize after expiration pruning.
func prunePending(pending map[pendingKey]callInfo, now time.Time, logger *config.Logger) {
	for k, v := range pending {
		if now.Sub(v.createdAt) > pendingEntryTTL {
			delete(pending, k)
		}
	}
	if len(pending) >= pendingMaxSize {
		clear(pending)
		logger.Debug("清理pending映射")
	}
}

// closeMessageFDs closes any Unix file descriptors attached to a monitored D-Bus
// message. godbus opens SCM_RIGHTS FDs on read, and ignoring them leaks FDs
// (e.g. pidfds from unrelated interfaces on the same bus connection).
func closeMessageFDs(msg *dbus.Message) {
	if msg == nil || len(msg.Body) == 0 {
		return
	}
	for _, item := range msg.Body {
		closeUnixFDs(item)
	}
}

func closeUnixFDs(v any) {
	switch x := v.(type) {
	case nil, bool, byte, int16, uint16, int32, uint32, int64, uint64, float64, string, dbus.ObjectPath, dbus.Signature, []string:
		return
	case dbus.UnixFD:
		_ = syscall.Close(int(x))
	case []dbus.UnixFD:
		for _, fd := range x {
			_ = syscall.Close(int(fd))
		}
	case dbus.Variant:
		closeUnixFDs(x.Value())
	case *dbus.Variant:
		if x != nil {
			closeUnixFDs(x.Value())
		}
	case []interface{}:
		for _, item := range x {
			closeUnixFDs(item)
		}
	case map[string]dbus.Variant:
		for _, val := range x {
			closeUnixFDs(val.Value())
		}
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			for i := 0; i < rv.Len(); i++ {
				closeUnixFDs(rv.Index(i).Interface())
			}
		case reflect.Map:
			iter := rv.MapRange()
			for iter.Next() {
				closeUnixFDs(iter.Value().Interface())
			}
		case reflect.Struct:
			for i := 0; i < rv.NumField(); i++ {
				if rv.Field(i).CanInterface() {
					closeUnixFDs(rv.Field(i).Interface())
				}
			}
		}
	}
}

// toStringSlice converts a raw D-Bus body value ([]string or []interface{}) to []string.
func toStringSlice(v interface{}) []string {
	if ss, ok := v.([]string); ok {
		return ss
	}
	if ii, ok := v.([]interface{}); ok {
		out := make([]string, 0, len(ii))
		for _, x := range ii {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
