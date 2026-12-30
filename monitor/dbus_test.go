package monitor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/loveyu/kde-dbus-notifications-events/config"
)

func buildDBusMsg(t *testing.T, msg *dbus.Message, serial uint32) *dbus.Message {
	t.Helper()
	if len(msg.Body) > 0 {
		msg.Headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(msg.Body...))
	}
	var buf bytes.Buffer
	if err := msg.EncodeTo(&buf, binary.LittleEndian); err != nil {
		t.Fatalf("EncodeTo failed: %v", err)
	}
	raw := buf.Bytes()
	// D-Bus wire header bytes [8:12] hold the uint32 serial.
	binary.LittleEndian.PutUint32(raw[8:12], serial)
	decoded, err := dbus.DecodeMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeMessage failed: %v", err)
	}
	if decoded.Serial() != serial {
		t.Fatalf("decoded serial = %d, want %d", decoded.Serial(), serial)
	}
	return decoded
}

func makeNotifyCall(t *testing.T, sender string, serial uint32, appName, summary, body string) *dbus.Message {
	t.Helper()
	return buildDBusMsg(t, &dbus.Message{
		Type: dbus.TypeMethodCall,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath(dbusNotifyPath)),
			dbus.FieldInterface: dbus.MakeVariant(dbusNotifyInterface),
			dbus.FieldMember:    dbus.MakeVariant(memberNotify),
			dbus.FieldSender:    dbus.MakeVariant(sender),
		},
		Body: []interface{}{
			appName,
			uint32(0),
			"",
			summary,
			body,
			[]string{},
			map[string]dbus.Variant{},
			int32(3600000),
		},
	}, serial)
}

func makeNotifyReply(t *testing.T, dest string, replySerial, notifyID uint32) *dbus.Message {
	t.Helper()
	return buildDBusMsg(t, &dbus.Message{
		Type: dbus.TypeMethodReply,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldReplySerial: dbus.MakeVariant(replySerial),
			dbus.FieldDestination: dbus.MakeVariant(dest),
			dbus.FieldSender:      dbus.MakeVariant(":1.41"),
		},
		Body: []interface{}{notifyID},
	}, 1000+notifyID)
}

func makeNotifyError(t *testing.T, dest string, replySerial uint32) *dbus.Message {
	t.Helper()
	return buildDBusMsg(t, &dbus.Message{
		Type: dbus.TypeError,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldErrorName:   dbus.MakeVariant("org.freedesktop.Notifications.Error.ExcessNotificationGeneration"),
			dbus.FieldReplySerial: dbus.MakeVariant(replySerial),
			dbus.FieldDestination: dbus.MakeVariant(dest),
			dbus.FieldSender:      dbus.MakeVariant(":1.41"),
		},
		Body: []interface{}{"Created too many similar notifications in quick succession"},
	}, 9000+replySerial)
}

func TestConcurrentSameSerialNotifyCallsDoNotCollide(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{StatusDir: dir, LogLevel: "error"}
	logger := config.NewLogger("error")
	tracker := newIDTracker(dir, logger)
	pending := make(map[pendingKey]callInfo)

	// Three concurrent short-lived clients (e.g. notify-send) all use serial=3.
	processMonitorMessage(makeNotifyCall(t, ":1.100", 3, "Gotify", "t1", "b1"), pending, cfg, logger, tracker)
	processMonitorMessage(makeNotifyCall(t, ":1.101", 3, "Gotify", "t2", "b2"), pending, cfg, logger, tracker)
	processMonitorMessage(makeNotifyCall(t, ":1.102", 3, "Gotify", "t3", "b3"), pending, cfg, logger, tracker)

	if len(pending) != 3 {
		t.Fatalf("pending len = %d, want 3", len(pending))
	}

	// Replies return out of order.
	processMonitorMessage(makeNotifyReply(t, ":1.100", 3, 5973), pending, cfg, logger, tracker)
	processMonitorMessage(makeNotifyReply(t, ":1.102", 3, 5975), pending, cfg, logger, tracker)
	processMonitorMessage(makeNotifyReply(t, ":1.101", 3, 5974), pending, cfg, logger, tracker)

	if len(pending) != 0 {
		t.Fatalf("pending len after replies = %d, want 0", len(pending))
	}

	data, err := os.ReadFile(filepath.Join(dir, "kde-dbus-notify-ids.txt"))
	if err != nil {
		t.Fatalf("read ids file failed: %v", err)
	}
	want := "5973\n5974\n5975\n"
	if string(data) != want {
		t.Fatalf("ids file = %q, want %q", string(data), want)
	}
}

func TestTypeErrorAndPendingPruneInPlace(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{StatusDir: dir, LogLevel: "error"}
	logger := config.NewLogger("error")
	tracker := newIDTracker(dir, logger)
	pending := make(map[pendingKey]callInfo)

	processMonitorMessage(makeNotifyCall(t, ":1.200", 3, "App", "s", "b"), pending, cfg, logger, tracker)
	processMonitorMessage(makeNotifyError(t, ":1.200", 3), pending, cfg, logger, tracker)
	if len(pending) != 0 {
		t.Fatalf("pending len after error reply = %d, want 0", len(pending))
	}

	now := time.Now()
	staleKey := pendingKey{sender: ":1.stale", serial: 1}
	freshKey := pendingKey{sender: ":1.fresh", serial: 2}
	pending[staleKey] = callInfo{sender: ":1.stale", createdAt: now.Add(-time.Minute)}
	pending[freshKey] = callInfo{sender: ":1.fresh", createdAt: now}
	prunePending(pending, now, logger)

	if _, ok := pending[staleKey]; ok {
		t.Fatalf("stale entry should have been pruned")
	}
	if _, ok := pending[freshKey]; !ok {
		t.Fatalf("fresh entry should have been kept")
	}

	for i := 0; i < pendingMaxSize+5; i++ {
		pending[pendingKey{sender: ":1.flood", serial: uint32(i + 10)}] = callInfo{createdAt: now}
	}
	prunePending(pending, now, logger)
	if len(pending) != 0 {
		t.Fatalf("pending len after overflow clear = %d, want 0", len(pending))
	}
}

func TestIDTrackerLifecycleAndPersistence(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{StatusDir: dir, LogLevel: "error"}
	logger := config.NewLogger("error")
	tracker := newIDTracker(dir, logger)
	idsPath := filepath.Join(dir, "kde-dbus-notify-ids.txt")

	tracker.Add(5974, logger)
	tracker.Add(5973, logger)
	tracker.Add(5974, logger) // duplicate replace should not duplicate lines

	data, err := os.ReadFile(idsPath)
	if err != nil {
		t.Fatalf("read ids file failed: %v", err)
	}
	if string(data) != "5973\n5974\n" {
		t.Fatalf("ids file = %q, want %q", string(data), "5973\n5974\n")
	}

	// Closing an unknown ID must not alter the active set.
	handleNotificationClosed(999999, 3, 1.0, cfg, logger, tracker)
	data, err = os.ReadFile(idsPath)
	if err != nil || string(data) != "5973\n5974\n" {
		t.Fatalf("ids file after unknown close = %q (err=%v), want %q", string(data), err, "5973\n5974\n")
	}

	// Simulate restart: new tracker loads existing active IDs from disk.
	restarted := newIDTracker(dir, logger)
	handleNotificationClosed(5973, 3, 2.0, cfg, logger, restarted)
	data, err = os.ReadFile(idsPath)
	if err != nil || string(data) != "5974\n" {
		t.Fatalf("ids file after closing 5973 = %q (err=%v), want %q", string(data), err, "5974\n")
	}

	handleNotificationClosed(5974, 2, 3.0, cfg, logger, restarted)
	if _, err := os.Stat(idsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ids file should be removed when empty, got err=%v", err)
	}
}

func TestCloseMessageFDsClosesAttachedUnixFDs(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{StatusDir: dir, LogLevel: "error"}
	logger := config.NewLogger("error")
	tracker := newIDTracker(dir, logger)
	pending := make(map[pendingKey]callInfo)

	r1, w1, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe 1 failed: %v", err)
	}
	defer w1.Close()

	r2, w2, err := os.Pipe()
	if err != nil {
		r1.Close()
		t.Fatalf("os.Pipe 2 failed: %v", err)
	}
	defer w2.Close()

	// Duplicate raw FDs so os.File finalizers do not double-close them.
	fd1, err := syscall.Dup(int(r1.Fd()))
	if err != nil {
		t.Fatalf("dup fd1 failed: %v", err)
	}
	r1.Close()

	fd2, err := syscall.Dup(int(r2.Fd()))
	if err != nil {
		_ = syscall.Close(fd1)
		t.Fatalf("dup fd2 failed: %v", err)
	}
	r2.Close()

	msg := &dbus.Message{
		Type: dbus.TypeMethodReply,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldReplySerial: dbus.MakeVariant(uint32(77)),
			dbus.FieldDestination: dbus.MakeVariant(":1.other"),
			dbus.FieldUnixFDs:     dbus.MakeVariant(uint32(2)),
		},
		Body: []interface{}{
			dbus.UnixFD(fd1),
			map[string]dbus.Variant{
				"nested": dbus.MakeVariant(dbus.UnixFD(fd2)),
			},
		},
	}

	processMonitorMessage(msg, pending, cfg, logger, tracker)

	if err := syscall.Close(fd1); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("fd1 should already be closed (EBADF), got err=%v", err)
	}
	if err := syscall.Close(fd2); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("fd2 should already be closed (EBADF), got err=%v", err)
	}
}

func TestIDTrackerCapsTrackedIDs(t *testing.T) {
	dir := t.TempDir()
	logger := config.NewLogger("error")
	idsPath := filepath.Join(dir, "kde-dbus-notify-ids.txt")

	// Seed an oversized legacy ids.txt (300 IDs: 1..300) and verify startup trims to newest 256.
	var seed bytes.Buffer
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&seed, "%d\n", i)
	}
	if err := os.WriteFile(idsPath, seed.Bytes(), 0o644); err != nil {
		t.Fatalf("write seed ids failed: %v", err)
	}

	tracker := newIDTracker(dir, logger)
	data, err := os.ReadFile(idsPath)
	if err != nil {
		t.Fatalf("read trimmed ids failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != maxTrackedIDs {
		t.Fatalf("startup trimmed count = %d, want %d", len(lines), maxTrackedIDs)
	}
	if lines[0] != "45" || lines[len(lines)-1] != "300" {
		t.Fatalf("startup trimmed range = [%s..%s], want [45..300]", lines[0], lines[len(lines)-1])
	}

	// Adding one more ID must evict the oldest (45) and keep [46..301].
	tracker.Add(301, logger)
	data, err = os.ReadFile(idsPath)
	if err != nil {
		t.Fatalf("read ids after Add failed: %v", err)
	}
	lines = strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != maxTrackedIDs || lines[0] != "46" || lines[len(lines)-1] != "301" {
		t.Fatalf("after Add(301) count=%d range=[%s..%s], want count=%d [46..301]", len(lines), lines[0], lines[len(lines)-1], maxTrackedIDs)
	}
}
