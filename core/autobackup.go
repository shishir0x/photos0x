package core

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	defaultAutoBackupInterval = 15 * time.Minute
	watcherDebounceDelay      = 2 * time.Second
)

// AutoBackupManager periodically scans configured folders, watches them for
// filesystem changes via fsnotify, and triggers automatic uploads of newly
// added or changed media files through UploadManager.
type AutoBackupManager struct {
	uploadManager  *UploadManager
	logger         *slog.Logger
	history        *AutoBackupHistory
	onStatusChange func(bool, []string)
	onScanComplete func(int)

	mu       sync.Mutex
	ticker   *time.Ticker
	watcher  *fsnotify.Watcher
	stopCh   chan struct{}
	running  bool
	scanning bool
}

// NewAutoBackupManager creates a manager with persistent upload tracking.
func NewAutoBackupManager(uploadManager *UploadManager, logger *slog.Logger, onStatusChange func(bool, []string)) *AutoBackupManager {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &AutoBackupManager{
		uploadManager:  uploadManager,
		logger:         logger,
		history:        NewAutoBackupHistory(""),
		onStatusChange: onStatusChange,
	}
}

func cleanMonitoredFolders(folders []string) []string {
	var cleaned []string
	for _, f := range folders {
		abs, err := filepath.Abs(filepath.Clean(f))
		if err != nil {
			abs = filepath.Clean(f)
		}
		isSub := false
		for _, existing := range cleaned {
			if areSameFolderPath(existing, abs) || isSubFolderPath(existing, abs) {
				isSub = true
				break
			}
		}
		if !isSub {
			cleaned = append(cleaned, abs)
		}
	}
	return cleaned
}

// SetOnScanComplete registers an optional callback invoked after each scan
// completes, reporting the number of new files queued.
func (m *AutoBackupManager) SetOnScanComplete(fn func(newFiles int)) {
	m.mu.Lock()
	m.onScanComplete = fn
	m.mu.Unlock()
}

// Start begins periodic scanning and fsnotify watching of configured backup
// folders, and immediately runs an initial scan. Idempotent.
func (m *AutoBackupManager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	cfg := currentConfig().AutoBackup
	folders := cleanMonitoredFolders(cfg.Folders)
	if len(folders) == 0 {
		m.logger.Info("auto-backup: no folders configured, periodic scan not started")
		return nil
	}

	interval := defaultAutoBackupInterval
	if cfg.IntervalMinutes > 0 {
		interval = time.Duration(cfg.IntervalMinutes) * time.Minute
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		m.logger.Warn("auto-backup: failed to create fsnotify watcher, using periodic scan only", "err", err)
		watcher = nil
	} else {
		exclude := currentConfig().Preferences.ExcludePattern
		for _, folder := range folders {
			m.watchTree(watcher, folder, exclude)
		}
	}

	m.ticker = time.NewTicker(interval)
	m.watcher = watcher
	m.stopCh = make(chan struct{})
	m.running = true

	go m.loop()
	go m.scanFolders(folders)

	m.logger.Info("auto-backup: started", "folders", folders, "interval", interval, "watching", watcher != nil)
	if m.onStatusChange != nil {
		m.onStatusChange(true, folders)
	}
	return nil
}

func (m *AutoBackupManager) watchTree(watcher *fsnotify.Watcher, root string, excludePattern string) {
	if watcher == nil {
		return
	}
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if excludePattern != "" && d.Name() == excludePattern {
			return filepath.SkipDir
		}
		if addErr := watcher.Add(path); addErr != nil {
			m.logger.Warn("auto-backup: failed to watch directory", "path", path, "err", addErr)
		}
		return nil
	})
}

// Stop shuts down periodic scanning and filesystem watching cleanly. Idempotent.
func (m *AutoBackupManager) Stop() {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return
	}

	m.running = false
	if m.stopCh != nil {
		close(m.stopCh)
		m.stopCh = nil
	}
	if m.ticker != nil {
		m.ticker.Stop()
		m.ticker = nil
	}
	if m.watcher != nil {
		_ = m.watcher.Close()
		m.watcher = nil
	}
	m.mu.Unlock()

	m.logger.Info("auto-backup: stopped")
	if m.onStatusChange != nil {
		m.onStatusChange(false, currentConfig().AutoBackup.Folders)
	}
}

// IsRunning reports whether the periodic scanner is currently active.
func (m *AutoBackupManager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Restart stops any running scanner and starts a fresh one with the current configuration.
func (m *AutoBackupManager) Restart() error {
	m.Stop()

	cfg := currentConfig().AutoBackup
	if !cfg.Enabled || len(cfg.Folders) == 0 {
		return nil
	}
	return m.Start()
}

// TriggerScan schedules an immediate scan of all configured backup folders.
func (m *AutoBackupManager) TriggerScan() {
	m.mu.Lock()
	folders := cleanMonitoredFolders(currentConfig().AutoBackup.Folders)
	running := m.running
	m.mu.Unlock()

	if running && len(folders) > 0 {
		go m.scanFolders(folders)
	}
}

// loop runs the periodic scanning interval and fsnotify debounced watcher.
func (m *AutoBackupManager) loop() {
	m.mu.Lock()
	ticker := m.ticker
	watcher := m.watcher
	stopCh := m.stopCh
	m.mu.Unlock()

	if ticker == nil || stopCh == nil {
		return
	}

	var watchEvents <-chan fsnotify.Event
	var watchErrors <-chan error
	if watcher != nil {
		watchEvents = watcher.Events
		watchErrors = watcher.Errors
	}

	var debounceTimer *time.Timer
	var debounceC <-chan time.Time
	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceC = nil
		}
	}
	resetDebounce := func() {
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(watcherDebounceDelay)
			debounceC = debounceTimer.C
		} else {
			stopDebounce()
			debounceTimer.Reset(watcherDebounceDelay)
			debounceC = debounceTimer.C
		}
	}
	defer stopDebounce()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			cfg := currentConfig().AutoBackup
			folders := cleanMonitoredFolders(cfg.Folders)
			if len(folders) > 0 {
				m.scanFolders(folders)
			}
		case ev, ok := <-watchEvents:
			if !ok {
				watchEvents = nil
				continue
			}
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) == 0 {
				continue
			}
			if isTemporaryDownloadFile(ev.Name) {
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					m.watchTree(watcher, ev.Name, currentConfig().Preferences.ExcludePattern)
				}
			}
			resetDebounce()
		case err, ok := <-watchErrors:
			if !ok {
				watchErrors = nil
				continue
			}
			m.logger.Warn("auto-backup: watcher error", "err", err)
		case <-debounceC:
			debounceC = nil
			cfg := currentConfig().AutoBackup
			folders := cleanMonitoredFolders(cfg.Folders)
			if len(folders) > 0 {
				m.scanFolders(folders)
			}
		}
	}
}

// scanFolders walks monitored folders, discovers new or modified media files,
// and forwards them directly to UploadManager.
func (m *AutoBackupManager) scanFolders(folders []string) {
	m.mu.Lock()
	if m.scanning || !m.running {
		m.mu.Unlock()
		return
	}
	m.scanning = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.scanning = false
		m.mu.Unlock()
	}()

	notifyScanComplete := func(count int) {
		m.mu.Lock()
		cb := m.onScanComplete
		m.mu.Unlock()
		if cb != nil {
			cb(count)
		}
	}

	if m.uploadManager != nil && m.uploadManager.IsRunning() {
		m.logger.Info("auto-backup: upload already in progress, skipping scan dispatch")
		notifyScanComplete(0)
		return
	}

	folders = cleanMonitoredFolders(folders)
	if len(folders) == 0 {
		notifyScanComplete(0)
		return
	}

	m.logger.Info("auto-backup: scanning folders", "folders", folders)
	opts := currentConfig().Preferences.UploadOptions()
	var readyPaths []string

	for _, folder := range folders {
		_ = filepath.WalkDir(folder, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}

			m.mu.Lock()
			running := m.running
			m.mu.Unlock()
			if !running {
				return filepath.SkipAll
			}

			if d.IsDir() {
				if opts.ExcludePattern != "" && d.Name() == opts.ExcludePattern {
					return filepath.SkipDir
				}
				return nil
			}

			if isTemporaryDownloadFile(path) {
				return nil
			}

			info, err := d.Info()
			if err != nil || info.Size() == 0 {
				return nil
			}

			if !opts.DisableUnsupportedFilesFilter && !isSupportedByGooglePhotos(path) {
				return nil
			}

			// If already uploaded with matching size and modtime, skip it
			if m.history.IsUploaded(path, info.Size(), info.ModTime().Unix()) {
				return nil
			}

			readyPaths = append(readyPaths, path)
			return nil
		})
	}

	if len(readyPaths) == 0 {
		m.logger.Info("auto-backup: scan completed, no new files")
		notifyScanComplete(0)
		return
	}

	m.logger.Info("auto-backup: scan completed", "newFiles", len(readyPaths))
	notifyScanComplete(len(readyPaths))

	if m.uploadManager == nil {
		m.logger.Warn("auto-backup: upload manager is nil; pending files not uploaded")
		return
	}

	// Sort low-to-high storage before dispatching
	sortPathsBySizeAscending(readyPaths)

	uploadOpts := opts
	uploadOpts.Recursive = true
	uploadOpts.DeleteFromHost = false
	uploadOpts.OnFileUploaded = func(path string, size int64, modTime int64) {
		_ = m.history.MarkUploaded(path, size, modTime)
	}

	m.uploadManager.Upload(readyPaths, uploadOpts)
}

// isTemporaryDownloadFile detects transient download/temp files from browsers or apps.
func isTemporaryDownloadFile(filename string) bool {
	base := filepath.Base(filename)
	if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "~$") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".crdownload", ".part", ".download", ".tmp", ".temp", ".aria2", ".partial":
		return true
	}
	return false
}
