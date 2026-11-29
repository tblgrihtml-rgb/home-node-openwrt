package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"homenode/services/home-api/internal/transmission"
)

// cleanupTorrentAppleDouble removes only macOS sidecars that belong to a
// torrent the user explicitly deleted, then prunes directories that are empty.
func cleanupTorrentAppleDouble(layout transmission.TorrentLayout, mediaRoot string, libraryRoots []string) (int, int, error) {
	mediaRoot, err := filepath.Abs(filepath.Clean(mediaRoot))
	if err != nil {
		return 0, 0, err
	}
	downloadDir, err := filepath.Abs(filepath.Clean(layout.DownloadDir))
	if err != nil || !pathWithin(mediaRoot, downloadDir) {
		return 0, 0, fmt.Errorf("torrent download directory is outside media root")
	}

	boundary := mediaRoot
	for _, candidate := range libraryRoots {
		candidate, err = filepath.Abs(filepath.Clean(candidate))
		if err != nil || !pathWithin(mediaRoot, candidate) || !pathWithin(candidate, downloadDir) {
			continue
		}
		if len(candidate) > len(boundary) {
			boundary = candidate
		}
	}

	var sidecarCount, directoryCount int
	var cleanupErr error
	for _, torrentFile := range layout.Files {
		relative := filepath.Clean(filepath.FromSlash(torrentFile.Name))
		if relative == "." || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("skip unsafe torrent path %q", torrentFile.Name))
			continue
		}
		filePath := filepath.Join(downloadDir, relative)
		if !pathWithin(downloadDir, filePath) || !pathWithin(mediaRoot, filePath) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("skip torrent path outside media root: %q", torrentFile.Name))
			continue
		}

		resolvedDir, resolveErr := filepath.EvalSymlinks(filepath.Dir(filePath))
		if resolveErr != nil {
			if !errors.Is(resolveErr, os.ErrNotExist) {
				cleanupErr = errors.Join(cleanupErr, resolveErr)
			}
			continue
		}
		if !pathWithin(mediaRoot, resolvedDir) || !pathWithin(boundary, resolvedDir) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("skip symlinked torrent directory %q", torrentFile.Name))
			continue
		}

		removed, removeErr := removeAppleDouble(filepath.Join(resolvedDir, "._"+filepath.Base(filePath)))
		sidecarCount += removed
		cleanupErr = errors.Join(cleanupErr, removeErr)

		for directory := resolvedDir; directory != boundary && pathWithin(boundary, directory); directory = filepath.Dir(directory) {
			removedDirectory, dirErr := removeEmptyDirectory(directory)
			if dirErr != nil {
				cleanupErr = errors.Join(cleanupErr, dirErr)
				break
			}
			if !removedDirectory {
				break
			}
			directoryCount++
			parent := filepath.Dir(directory)
			removedSidecar, sidecarErr := removeAppleDouble(filepath.Join(parent, "._"+filepath.Base(directory)))
			sidecarCount += removedSidecar
			cleanupErr = errors.Join(cleanupErr, sidecarErr)
		}
	}
	return sidecarCount, directoryCount, cleanupErr
}

func pathWithin(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative))
}

func removeAppleDouble(path string) (int, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	return 1, nil
}

func removeEmptyDirectory(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	if len(entries) != 0 {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
