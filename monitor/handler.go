package monitor

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/loveyu/kde-dbus-notifications-events/config"
)

// Action represents a single notification action button.
type Action struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// createdEvent is the JSON written when a notification is first created.
// Fields are populated from the Notify() D-Bus method call parameters.
type createdEvent struct {
	// --- compatibility fields (scheme C; some filled from Notify params) ---
	NotifyID  uint32  `json:"notifyId"`
	AppName   string  `json:"appName"` // from Notify.app_name
	Title     string  `json:"title"`   // from Notify.summary
	Message   string  `json:"message"` // from Notify.body
	Timestamp float64 `json:"timestamp"`
	Action    string  `json:"action"` // always "created"

	// --- enriched fields ---
	AppIcon       string   `json:"appIcon,omitempty"`   // from Notify.app_icon
	ReplaceId     uint32   `json:"replaceId,omitempty"` // >0 means replaces an existing notification
	Actions       []Action `json:"actions,omitempty"`   // action buttons available to the user
	ExpireTimeout int32    `json:"expireTimeout"`       // ms; -1=server default, 0=never
}

// clickedEvent is the JSON written when an action button is clicked (ActionInvoked signal).
type clickedEvent struct {
	// --- compatibility fields ---
	NotifyID  uint32  `json:"notifyId"`
	Timestamp float64 `json:"timestamp"`
	Action    string  `json:"action"` // always "clicked"

	// --- enriched fields ---
	// ActionKey is the identifier of the button that was activated.
	// "default" conventionally means the main body of the notification was clicked.
	// Other values are application-defined (e.g. "reply", "mark-as-read", "dismiss").
	ActionKey string `json:"actionKey"`
}

// closedEvent is the JSON written when a notification disappears (NotificationClosed signal).
type closedEvent struct {
	// --- compatibility fields ---
	NotifyID  uint32  `json:"notifyId"`
	Timestamp float64 `json:"timestamp"`

	// --- enriched fields ---
	// Reason codes per freedesktop.org Desktop Notifications Specification:
	//   1 = expired   — notification timed out automatically
	//   2 = dismissed — user closed it (clicked X, swiped away, etc.)
	//   3 = closed    — application explicitly called CloseNotification()
	//   4 = undefined — implementation-specific / reserved
	Reason     uint32 `json:"reason"`
	ReasonText string `json:"reasonText"` // human-readable English description
}

const maxTrackedIDs = 256

// idTracker maintains the set of active (unclosed) notification IDs and keeps
// kde-dbus-notify-ids.txt synchronized via atomic writes.
type idTracker struct {
	mu      sync.Mutex
	idsPath string
	active  map[uint32]struct{}
}

// newIDTracker initializes an idTracker by loading any existing IDs from disk so
// active notifications survive monitor restarts or 1-hour re-listen cycles.
func newIDTracker(statusDir string, logger *config.Logger) *idTracker {
	t := &idTracker{
		idsPath: filepath.Join(statusDir, "kde-dbus-notify-ids.txt"),
		active:  make(map[uint32]struct{}),
	}

	f, err := os.Open(t.idsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Warn(fmt.Sprintf("读取已有IDs文件失败: %v", err))
		}
		return t
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		id, err := strconv.ParseUint(line, 10, 32)
		if err == nil && id > 0 {
			t.active[uint32(id)] = struct{}{}
		}
	}
	if t.trimToMaxLocked() {
		logger.Warn(fmt.Sprintf("已有IDs文件超过上限 %d，已裁剪仅保留最新活跃条目", maxTrackedIDs))
		t.syncFileLocked(logger, 0)
	}
	return t
}

// Add records notifyID as active and atomically rewrites the IDs file.
func (t *idTracker) Add(notifyID uint32, logger *config.Logger) {
	if t == nil || notifyID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	t.active[notifyID] = struct{}{}
	t.trimToMaxLocked()
	t.syncFileLocked(logger, notifyID)
}

// trimToMaxLocked evicts the oldest (lowest) IDs when active tracking exceeds maxTrackedIDs,
// protecting clean-notifications scripts against unbounded backlog growth if NotificationClosed
// signals are ever missed across Plasma crashes.
func (t *idTracker) trimToMaxLocked() bool {
	if len(t.active) <= maxTrackedIDs {
		return false
	}
	ids := make([]uint32, 0, len(t.active))
	for id := range t.active {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	evict := len(ids) - maxTrackedIDs
	for _, id := range ids[:evict] {
		delete(t.active, id)
	}
	return true
}

// Remove deletes notifyID from the active set and updates (or removes) the IDs file.
// Unknown IDs (such as synthetic CloseNotification probes) are ignored without disk I/O.
func (t *idTracker) Remove(notifyID uint32, logger *config.Logger) {
	if t == nil || notifyID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if _, ok := t.active[notifyID]; !ok {
		return
	}
	delete(t.active, notifyID)
	t.syncFileLocked(logger, notifyID)
}

func (t *idTracker) syncFileLocked(logger *config.Logger, notifyID uint32) {
	if len(t.active) == 0 {
		if err := os.Remove(t.idsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Error(fmt.Sprintf("删除空IDs文件失败: %v", err))
		} else {
			logger.Debug(fmt.Sprintf("活跃通知已清空，移除IDs文件: %s", t.idsPath))
		}
		return
	}

	ids := make([]uint32, 0, len(t.active))
	for id := range t.active {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	var buf bytes.Buffer
	for _, id := range ids {
		fmt.Fprintf(&buf, "%d\n", id)
	}

	if err := writeFileAtomic(buf.Bytes(), t.idsPath, 0o644); err != nil {
		logger.Error(fmt.Sprintf("写入IDs文件失败 %s: %v", t.idsPath, err))
		return
	}
	logger.Debug(fmt.Sprintf("更新活跃通知IDs文件: %s (count=%d, notifyId=%d)", t.idsPath, len(ids), notifyID))
}

// closeReasonText maps a NotificationClosed reason code to a short description.
func closeReasonText(reason uint32) string {
	switch reason {
	case 1:
		return "expired"
	case 2:
		return "dismissed"
	case 3:
		return "closed"
	default:
		return "unknown"
	}
}

// parseActions converts the flat D-Bus actions array [key1, label1, key2, label2, ...]
// into typed Action structs. Unpaired trailing keys are kept with an empty label.
func parseActions(flat []string) []Action {
	out := make([]Action, 0, len(flat)/2)
	for i := 0; i+1 < len(flat); i += 2 {
		out = append(out, Action{Key: flat[i], Label: flat[i+1]})
	}
	if len(flat)%2 != 0 {
		out = append(out, Action{Key: flat[len(flat)-1]})
	}
	return out
}

func handleActionInvoked(notifyID uint32, actionKey string, ts float64, cfg *config.Config, logger *config.Logger) {
	ev := clickedEvent{
		NotifyID:  notifyID,
		Timestamp: ts,
		Action:    "clicked",
		ActionKey: actionKey,
	}
	path := filepath.Join(cfg.StatusDir, "kde-dbus-notify-clicked.json")
	logger.Info(fmt.Sprintf("信号捕获: member=ActionInvoked, notifyId=%d, actionKey=%q",
		notifyID, actionKey))
	writeJSON(ev, path, notifyID, logger)
}

func handleNotificationClosed(notifyID, reason uint32, ts float64, cfg *config.Config, logger *config.Logger, tracker *idTracker) {
	ev := closedEvent{
		NotifyID:   notifyID,
		Timestamp:  ts,
		Reason:     reason,
		ReasonText: closeReasonText(reason),
	}
	path := filepath.Join(cfg.StatusDir, "kde-dbus-notify-closed.json")
	logger.Info(fmt.Sprintf("信号捕获: member=NotificationClosed, notifyId=%d, reason=%d(%s)",
		notifyID, reason, ev.ReasonText))
	writeJSON(ev, path, notifyID, logger)
	tracker.Remove(notifyID, logger)
}

func handleNotifyCreated(notifyID uint32, ts float64, ci callInfo, cfg *config.Config, logger *config.Logger, tracker *idTracker) {
	ev := createdEvent{
		NotifyID:      notifyID,
		AppName:       ci.appName,
		Title:         ci.summary,
		Message:       ci.body,
		Timestamp:     ts,
		Action:        "created",
		AppIcon:       ci.appIcon,
		ReplaceId:     ci.replaceId,
		Actions:       parseActions(ci.actions),
		ExpireTimeout: ci.expireTimeout,
	}
	path := filepath.Join(cfg.StatusDir, "kde-dbus-notify-created.json")
	logger.Info(fmt.Sprintf("通知创建: notifyId=%d, app=%q, summary=%q, actions=%d个",
		notifyID, ci.appName, ci.summary, len(ev.Actions)))
	writeJSON(ev, path, notifyID, logger)
	tracker.Add(notifyID, logger)
}

// writeJSON atomically writes v as JSON to path (tmp file + rename).
func writeJSON(v any, path string, notifyID uint32, logger *config.Logger) {
	data, err := json.Marshal(v)
	if err != nil {
		logger.Error(fmt.Sprintf("JSON序列化失败: %v", err))
		return
	}

	if err := writeFileAtomic(data, path, 0o600); err != nil {
		logger.Error(fmt.Sprintf("写入状态文件失败 %s: %v", path, err))
		return
	}
	logger.Debug(fmt.Sprintf("写入状态文件: %s (notifyId=%d)", path, notifyID))
}

// writeFileAtomic writes data to a temporary file in the same directory and renames it into place.
func writeFileAtomic(data []byte, path string, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".kde-notify-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()

	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("写入临时文件失败: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("关闭临时文件失败: %w", closeErr)
	}
	if perm != 0o600 {
		if err := os.Chmod(tmpPath, perm); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("设置临时文件权限失败: %w", err)
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
