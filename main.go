//go:build !cli

package main

import (
	"embed"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"app/core"
	"app/internal/cli"
	"app/internal/gui"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/appicon.png
var appIcon []byte

var title = "photos0x v" + getAppVersion()

func main() {
	// Run the CLI when the arguments name one of its commands; otherwise start the GUI.
	if cli.IsCLIInvocation(os.Args[1:]) {
		os.Exit(cli.Run(os.Args[1:], cli.Info{
			ExecutableName: "photos0x",
			HasGUI:         true,
			Version:        getAppVersion(),
		}))
	}

	runGUI()
}

func runGUI() {
	normalizeFrontendDevServerURL()

	var mainWindow *application.WebviewWindow
	configManager := &core.ConfigManager{}
	wailsApp := application.New(application.Options{
		Name:        "com.shishir0x.photos0x",
		Description: "Google Photos unofficial client",
		Icon:        appIcon,
		Services: []application.Service{
			application.NewService(configManager),
		},
		Assets: application.AssetOptions{
			Handler: application.BundledAssetFileServer(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		Windows: application.WindowsOptions{
			DisableQuitOnLastWindowClosed: true,
			WebviewUserDataPath:           getWebviewUserDataPath(),
		},
		Linux: application.LinuxOptions{
			DisableQuitOnLastWindowClosed: true,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.shishir0x.photos0x",
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				if mainWindow != nil {
					mainWindow.Show()
					mainWindow.Focus()
				}
			},
		},
	})

	window := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:               title,
		Frameless:           false,
		Width:               420,
		Height:              620,
		MinWidth:            380,
		MinHeight:           540,
		EnableFileDrop:      true,
		DisableResize:       false,
		MaximiseButtonState: application.ButtonEnabled,
		BackgroundType:      application.BackgroundTypeTranslucent,
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 0,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInset,
		},
		URL: "/",
	})
	mainWindow = window

	uploadManager := core.NewUploadManager(gui.NewWailsReporter(wailsApp), wailsApp.Logger)

	// Create auto-backup manager; notify the frontend whenever state changes.
	autoBackupManager := core.NewAutoBackupManager(uploadManager, wailsApp.Logger, func(enabled bool, folders []string) {
		if folders == nil {
			folders = []string{}
		}
		cfg := core.CurrentAutoBackupConfig()
		wailsApp.Event.Emit("autoBackupStatus", gui.AutoBackupStatus{
			Enabled:         enabled,
			Folders:         folders,
			IntervalMinutes: cfg.IntervalMinutes,
		})
	})
	autoBackupManager.SetOnScanComplete(func(newFiles int) {
		wailsApp.Event.Emit("autoBackupScanComplete", newFiles)
	})

	// Start the watcher/scheduler now if auto-backup was already enabled at launch.
	if cfg := core.CurrentAutoBackupConfig(); cfg.Enabled && len(cfg.Folders) > 0 {
		if err := autoBackupManager.Start(); err != nil {
			wailsApp.Logger.Error("auto-backup: failed to start at launch", "err", err)
		}
	}

	// Listen for upload cancel event (cancels the entire batch)
	wailsApp.Event.On("uploadCancel", func(e *application.CustomEvent) {
		uploadManager.Cancel()
	})

	// Listen for upload pause and resume events
	wailsApp.Event.On("uploadPause", func(e *application.CustomEvent) {
		uploadManager.Pause()
	})
	wailsApp.Event.On("uploadResume", func(e *application.CustomEvent) {
		uploadManager.Resume()
	})

	// Listen for individual file / thread upload cancel event (cancels current file and moves to next)
	wailsApp.Event.On("uploadCancelFile", func(e *application.CustomEvent) {
		switch v := e.Data.(type) {
		case core.CancelUploadFileEvent:
			uploadManager.CancelWorkerOrFile(v.WorkerID, v.FilePath)
		case map[string]any:
			workerID := -1
			if wid, ok := v["workerId"].(float64); ok {
				workerID = int(wid)
			}
			filePath, _ := v["filePath"].(string)
			uploadManager.CancelWorkerOrFile(workerID, filePath)
		case float64:
			uploadManager.CancelWorker(int(v))
		case int:
			uploadManager.CancelWorker(v)
		case string:
			uploadManager.CancelFile(v)
		default:
			wailsApp.Logger.Warn("uploadCancelFile: unhandled data type", "type", fmt.Sprintf("%T", e.Data))
		}
	})

	window.OnWindowEvent(events.Common.WindowFilesDropped, func(event *application.WindowEvent) {
		paths := event.Context().DroppedFiles()
		dropTarget := event.Context().DropTargetDetails()

		var dropZone string
		if dropTarget != nil {
			dropZone = dropTarget.Attributes["data-drop-zone"]
			wailsApp.Logger.Info("Drop target detected",
				"dropZone", dropZone,
				"elementID", dropTarget.ElementID)
		}

		// Emit event to frontend with drop details
		wailsApp.Event.Emit("files-dropped", core.FilesDroppedEvent{
			Files:    paths,
			DropZone: dropZone,
		})
	})

	// Listen for upload request from frontend (after drop zone is determined)
	wailsApp.Event.On("startUpload", func(e *application.CustomEvent) {
		if data, ok := e.Data.(core.StartUploadEvent); ok {
			wailsApp.Logger.Info("Starting upload", "fileCount", len(data.Files))
			uploadManager.Upload(data.Files, configManager.SessionUploadOptions())
		} else {
			wailsApp.Logger.Error("startUpload: unexpected data type", "type", fmt.Sprintf("%T", e.Data))
		}
	})

	// Listen for auto-backup toggle from frontend
	wailsApp.Event.On("setAutoBackupEnabled", func(e *application.CustomEvent) {
		enabled, _ := e.Data.(bool)
		configManager.SetAutoBackupEnabled(enabled)
		if enabled {
			if err := autoBackupManager.Restart(); err != nil {
				wailsApp.Logger.Error("auto-backup: failed to restart", "err", err)
			}
		} else {
			autoBackupManager.Stop()
		}
	})

	// Listen for folder-list or interval changes from frontend
	wailsApp.Event.On("restartAutoBackup", func(e *application.CustomEvent) {
		if err := autoBackupManager.Restart(); err != nil {
			wailsApp.Logger.Error("auto-backup: failed to restart after config change", "err", err)
		}
	})

	// Listen for manual scan trigger from frontend
	wailsApp.Event.On("triggerAutoBackupScan", func(e *application.CustomEvent) {
		autoBackupManager.TriggerScan()
	})

	// Set up system tray for background running
	systemTray := wailsApp.SystemTray.New()
	if len(appIcon) > 0 {
		systemTray.SetIcon(appIcon)
	}
	systemTray.SetTooltip("photos0x - Google Photos Backup")

	trayMenu := application.NewMenu()
	trayMenu.Add("Open photos0x").OnClick(func(ctx *application.Context) {
		window.Show()
		window.Focus()
	})
	trayMenu.Add("Scan Now").OnClick(func(ctx *application.Context) {
		autoBackupManager.TriggerScan()
	})
	trayMenu.AddSeparator()
	var isQuitting bool
	trayMenu.Add("Quit").OnClick(func(ctx *application.Context) {
		isQuitting = true
		autoBackupManager.Stop()
		wailsApp.Quit()
	})
	systemTray.SetMenu(trayMenu)

	systemTray.OnClick(func() {
		window.Show()
		window.Focus()
	})

	// Intercept window close so it minimizes to system tray instead of exiting
	window.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		if !isQuitting {
			event.Cancel()
			window.Hide()
		}
	})

	err := wailsApp.Run()
	autoBackupManager.Stop() // clean shutdown
	_ = core.CloseAppDatabase()
	if err != nil {
		log.Fatal(err)
	}
}

func normalizeFrontendDevServerURL() {
	const envName = "FRONTEND_DEVSERVER_URL"

	value := os.Getenv(envName)
	value = strings.Replace(value, "http://localhost:", "http://127.0.0.1:", 1)
	value = strings.Replace(value, "https://localhost:", "https://127.0.0.1:", 1)
	if value != os.Getenv(envName) {
		_ = os.Setenv(envName, value)
	}
}

// getWebviewUserDataPath determines and validates a dedicated, writable directory for WebView2 runtime data.
// It prioritizes %APPDATA%\photos0x\webview, %LOCALAPPDATA%\photos0x\webview, and falls back to %TEMP%\photos0x\webview,
// performing an active write test to guarantee Edge WebView2 will not fail with data directory errors.
func getWebviewUserDataPath() string {
	// Clean up legacy erroneous directory created by unconfigured Wails binaries if present
	if appData := os.Getenv("APPDATA"); appData != "" {
		legacyPath := filepath.Join(appData, "photos0x.exe")
		if fi, err := os.Stat(legacyPath); err == nil && fi.IsDir() {
			_ = os.RemoveAll(legacyPath)
		}
	}

	candidates := make([]string, 0, 4)
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		candidates = append(candidates, filepath.Join(dir, "photos0x", "webview"))
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		candidates = append(candidates, filepath.Join(appData, "photos0x", "webview"))
	}
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		candidates = append(candidates, filepath.Join(localAppData, "photos0x", "webview"))
	}
	candidates = append(candidates, filepath.Join(os.TempDir(), "photos0x", "webview"))

	seen := make(map[string]bool)
	for _, path := range candidates {
		cleaned := filepath.Clean(path)
		if seen[cleaned] {
			continue
		}
		seen[cleaned] = true

		if err := os.MkdirAll(cleaned, 0o755); err != nil {
			continue
		}
		testFile := filepath.Join(cleaned, ".writetest")
		if err := os.WriteFile(testFile, []byte("ok"), 0o644); err == nil {
			_ = os.Remove(testFile)
			return cleaned
		}
	}

	return ""
}
