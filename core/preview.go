package core

import (
	"fmt"
	"os"
	"path/filepath"
)

// BackupPreviewResult summarizes a read-only dry-run scan of a folder.
type BackupPreviewResult struct {
	Folder               string `json:"folder"`
	TotalFiles           int    `json:"totalFiles"`
	SupportedFiles       int    `json:"supportedFiles"`
	AlreadyBackedUp      int    `json:"alreadyBackedUp"`
	NewFiles             int    `json:"newFiles"`
	UnsupportedFiles     int    `json:"unsupportedFiles"`
	EstimatedUploadBytes int64  `json:"estimatedUploadBytes"`
}

// PreviewBackupFolder scans folderPath without uploading or modifying any local
// or remote state, returning counts and estimated upload size.
func PreviewBackupFolder(folderPath string) (BackupPreviewResult, error) {
	res := BackupPreviewResult{Folder: folderPath}
	if folderPath == "" {
		return res, fmt.Errorf("folder path is required")
	}

	info, err := os.Stat(folderPath)
	if err != nil {
		return res, fmt.Errorf("cannot access folder: %w", err)
	}
	if !info.IsDir() {
		return res, fmt.Errorf("path is not a directory")
	}

	opts := currentConfig().Preferences.UploadOptions()
	history := NewAutoBackupHistory("")

	err = filepath.WalkDir(folderPath, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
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

		fi, statErr := d.Info()
		if statErr != nil || fi.Size() == 0 {
			return nil
		}

		res.TotalFiles++

		if !opts.DisableUnsupportedFilesFilter && !isSupportedByGooglePhotos(path) {
			res.UnsupportedFiles++
			return nil
		}

		res.SupportedFiles++

		if history.IsUploaded(path, fi.Size(), fi.ModTime().Unix()) {
			res.AlreadyBackedUp++
			return nil
		}

		res.NewFiles++
		res.EstimatedUploadBytes += fi.Size()
		return nil
	})
	if err != nil {
		return res, fmt.Errorf("failed to scan folder: %w", err)
	}

	return res, nil
}
