package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/awdball/awdex/internal/util"
)

const (
	transcodeMaxCacheBytes int64 = 10 * 1024 * 1024 * 1024 // 10 GiB
	transcodeTimeout             = 15 * time.Minute
)

type transcodeJob struct {
	done chan struct{}
	err  error
}

var (
	transcodeMu       sync.Mutex
	transcodeInFlight = make(map[string]*transcodeJob)
	transcodeInitOnce sync.Once
)

func (s *Server) transcodeCacheDir() string {
	dir := filepath.Join(s.cfg.DataDir, "cache", "transcode")
	transcodeInitOnce.Do(func() {
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Printf("[transcode] failed to create cache dir %s: %v", dir, err)
			return
		}
		// Clean up any leftover .tmp files from prior interrupted runs
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".tmp") {
					_ = os.Remove(filepath.Join(dir, e.Name()))
				}
			}
		}
	})
	return dir
}

func transcodeCacheKey(fullPath string, fi os.FileInfo) string {
	raw := fmt.Sprintf("%s|%d|%d|faststart-v1", fullPath, fi.Size(), fi.ModTime().UnixNano())
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

func (s *Server) handleTranscode(w http.ResponseWriter, r *http.Request) {
	if !s.thumbs.HasFFmpeg() {
		http.Error(w, "FFmpeg is not available on this server", http.StatusNotImplemented)
		return
	}

	relPath := util.CleanRelativePath(r.URL.Query().Get("path"))
	fullPath := filepath.Join(s.cfg.RootDir, filepath.FromSlash(strings.TrimPrefix(relPath, "/")))

	fi, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "Video not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Permission denied", http.StatusForbidden)
		return
	}

	if fi.IsDir() {
		http.Error(w, "Cannot transcode a directory", http.StatusBadRequest)
		return
	}

	s.streamFFmpegMP4(w, r, fullPath, strings.TrimSpace(r.URL.Query().Get("ss")))
}

func (s *Server) streamFFmpegMP4(w http.ResponseWriter, r *http.Request, fullPath string, _ string) {
	fi, err := os.Stat(fullPath)
	if err != nil {
		http.Error(w, "Video not found", http.StatusNotFound)
		return
	}

	cacheDir := s.transcodeCacheDir()
	key := transcodeCacheKey(fullPath, fi)
	cachePath := filepath.Join(cacheDir, key+".mp4")

	if err := s.ensureTranscodedMP4(r.Context(), fullPath, cachePath); err != nil {
		if r.Context().Err() != nil {
			return
		}
		log.Printf("[transcode] failed for %s: %v", fullPath, err)
		http.Error(w, "Video transcoding failed", http.StatusInternalServerError)
		return
	}

	f, err := os.Open(cachePath)
	if err != nil {
		log.Printf("[transcode] failed to open cached mp4 %s: %v", cachePath, err)
		http.Error(w, "Failed to open transcoded video", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	cachedStat, err := f.Stat()
	if err != nil {
		http.Error(w, "Failed to stat transcoded video", http.StatusInternalServerError)
		return
	}

	// Touch mtime opportunistically for LRU cache eviction
	now := time.Now()
	if now.Sub(cachedStat.ModTime()) > time.Hour {
		_ = os.Chtimes(cachePath, now, now)
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// http.ServeContent handles HEAD, Content-Length, Accept-Ranges, and 206 Partial Content
	http.ServeContent(w, r, filepath.Base(cachePath), cachedStat.ModTime(), f)
}

func (s *Server) ensureTranscodedMP4(ctx context.Context, fullPath, cachePath string) error {
	if fi, err := os.Stat(cachePath); err == nil && fi.Size() > 0 {
		return nil
	}

	transcodeMu.Lock()
	// Re-check under lock in case another goroutine just finished
	if fi, err := os.Stat(cachePath); err == nil && fi.Size() > 0 {
		transcodeMu.Unlock()
		return nil
	}

	job, exists := transcodeInFlight[cachePath]
	if !exists {
		job = &transcodeJob{done: make(chan struct{})}
		transcodeInFlight[cachePath] = job
		go func() {
			err := s.runFFmpegFaststart(fullPath, cachePath)
			transcodeMu.Lock()
			job.err = err
			close(job.done)
			delete(transcodeInFlight, cachePath)
			transcodeMu.Unlock()

			if err == nil {
				go s.pruneTranscodeCache()
			}
		}()
	}
	transcodeMu.Unlock()

	select {
	case <-job.done:
		return job.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) runFFmpegFaststart(fullPath, cachePath string) error {
	start := time.Now()
	tmpPath := cachePath + ".tmp"
	_ = os.Remove(tmpPath)

	ctx, cancel := context.WithTimeout(context.Background(), transcodeTimeout)
	defer cancel()

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-threads", "4",
		"-i", fullPath,
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-profile:v", "main",
		"-level", "4.0",
		"-crf", "23",
		"-pix_fmt", "yuv420p",
		"-c:a", "aac",
		"-b:a", "128k",
		"-ac", "2",
		"-ar", "44100",
		"-max_muxing_queue_size", "1024",
		"-movflags", "+faststart",
		"-f", "mp4",
		tmpPath,
	}

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ffmpeg failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}

	if err := os.Rename(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to finalize cache file: %w", err)
	}

	if fi, err := os.Stat(cachePath); err == nil {
		log.Printf("[transcode] cached faststart mp4 for %s (%d bytes) in %v", filepath.Base(fullPath), fi.Size(), time.Since(start).Round(time.Millisecond))
	}
	return nil
}

func (s *Server) pruneTranscodeCache() {
	dir := s.transcodeCacheDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	type cachedFile struct {
		path    string
		size    int64
		modTime time.Time
	}

	var files []cachedFile
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		files = append(files, cachedFile{
			path:    filepath.Join(dir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}

	if total <= transcodeMaxCacheBytes {
		return
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})

	for _, f := range files {
		if total <= transcodeMaxCacheBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
			log.Printf("[transcode] evicted old cache file %s (%d bytes)", filepath.Base(f.path), f.size)
		}
	}
}
