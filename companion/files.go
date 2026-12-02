package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const partSuffix = ".pcremote-part"

func (s *Server) findRoot(name string) (Root, bool) {
	for _, r := range s.cfg.Roots {
		if strings.EqualFold(r.Name, name) {
			return r, true
		}
	}
	return Root{}, false
}

// resolve maps (root name, relative path) to an absolute path that is
// guaranteed to stay inside the root, following symlinks.
func (s *Server) resolve(rootName, rel string, mustExist bool) (string, error) {
	root, ok := s.findRoot(rootName)
	if !ok {
		return "", errors.New("unknown folder")
	}
	base, err := filepath.Abs(root.Path)
	if err != nil {
		return "", err
	}
	if rb, err := filepath.EvalSymlinks(base); err == nil {
		base = rb
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	clean := filepath.Clean("/" + rel) // removes any ../
	full := filepath.Join(base, filepath.FromSlash(clean))

	// Resolve symlinks on the longest existing prefix and check containment.
	check := full
	for {
		if _, err := os.Lstat(check); err == nil {
			break
		}
		parent := filepath.Dir(check)
		if parent == check {
			break
		}
		check = parent
	}
	real, err := filepath.EvalSymlinks(check)
	if err != nil {
		return "", err
	}
	if !within(base, real) {
		return "", errors.New("path escapes folder")
	}
	if mustExist {
		if _, err := os.Stat(full); err != nil {
			return "", err
		}
	}
	return full, nil
}

func within(base, p string) bool {
	r, err := filepath.Rel(base, p)
	if err != nil {
		return false
	}
	return r == "." || (!strings.HasPrefix(r, "..") && !filepath.IsAbs(r))
}

func (s *Server) handleRoots(w http.ResponseWriter, r *http.Request) {
	type out struct {
		Name string `json:"name"`
	}
	list := []out{}
	for _, rt := range s.cfg.Roots {
		list = append(list, out{rt.Name})
	}
	writeJSON(w, 200, map[string]any{"roots": list})
}

type entry struct {
	Name     string    `json:"name"`
	Dir      bool      `json:"dir"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "GET only")
		return
	}
	q := r.URL.Query()
	p, err := s.resolve(q.Get("root"), q.Get("path"), true)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	des, err := os.ReadDir(p)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	list := []entry{}
	for _, de := range des {
		if strings.HasSuffix(de.Name(), partSuffix) {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		list = append(list, entry{Name: de.Name(), Dir: de.IsDir(), Size: info.Size(), Modified: info.ModTime().UTC()})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Dir != list[j].Dir {
			return list[i].Dir
		}
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	writeJSON(w, 200, map[string]any{"path": q.Get("path"), "entries": list})
}

// handleDownload serves a file with HTTP Range support, so the app can
// resume an interrupted download.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, 405, "GET only")
		return
	}
	q := r.URL.Query()
	p, err := s.resolve(q.Get("root"), q.Get("path"), true)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	f, err := os.Open(p)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeErr(w, 400, "not a file")
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(p)))
	http.ServeContent(w, r, filepath.Base(p), info.ModTime(), f)
}

// handleUpload implements a simple resumable upload:
//
//	GET  ?root&path              -> {"received": N}  (bytes already stored)
//	PUT  ?root&path&offset=N     -> body is the next chunk, written at N
//	POST ?root&path&finish=1     -> moves the finished file into place
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	dst, err := s.resolve(q.Get("root"), q.Get("path"), false)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if q.Get("path") == "" || strings.HasSuffix(q.Get("path"), "/") {
		writeErr(w, 400, "path must name a file")
		return
	}
	part := dst + partSuffix

	switch r.Method {
	case http.MethodGet:
		var n int64
		if info, err := os.Stat(part); err == nil {
			n = info.Size()
		}
		writeJSON(w, 200, map[string]any{"received": n})

	case http.MethodPut:
		off, err := strconv.ParseInt(q.Get("offset"), 10, 64)
		if err != nil || off < 0 {
			writeErr(w, 400, "offset required")
			return
		}
		if !s.cfg.AllowOverwrite {
			if _, err := os.Stat(dst); err == nil {
				writeErr(w, 409, "file already exists")
				return
			}
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		defer f.Close()
		info, _ := f.Stat()
		if off > info.Size() {
			writeErr(w, 416, fmt.Sprintf("offset %d is past the %d bytes received", off, info.Size()))
			return
		}
		if err := f.Truncate(off); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, 64<<20))
		if err != nil {
			// Keep what arrived; the client asks for "received" and resumes.
			writeErr(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"received": off + n})

	case http.MethodPost:
		if q.Get("finish") != "1" {
			writeErr(w, 400, "finish=1 required")
			return
		}
		if _, err := os.Stat(part); err != nil {
			writeErr(w, 404, "nothing uploaded")
			return
		}
		if !s.cfg.AllowOverwrite {
			if _, err := os.Stat(dst); err == nil {
				writeErr(w, 409, "file already exists")
				return
			}
		} else {
			_ = os.Remove(dst)
		}
		if err := os.Rename(part, dst); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		info, _ := os.Stat(dst)
		writeJSON(w, 200, map[string]any{"done": true, "size": info.Size()})

	default:
		writeErr(w, 405, "GET, PUT or POST")
	}
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "POST only")
		return
	}
	q := r.URL.Query()
	p, err := s.resolve(q.Get("root"), q.Get("path"), false)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
