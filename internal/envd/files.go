package envd

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// maxUpload caps a single file write.
const maxUpload = 100 << 20

type fileInfo struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"` // file | dir | symlink | other
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

func newFileInfo(path string, fi os.FileInfo) fileInfo {
	typ := "other"
	switch m := fi.Mode(); {
	case m.IsRegular():
		typ = "file"
	case m.IsDir():
		typ = "dir"
	case m&os.ModeSymlink != 0:
		typ = "symlink"
	}
	return fileInfo{Name: fi.Name(), Path: path, Type: typ, Size: fi.Size(), ModTime: fi.ModTime().UTC()}
}

// queryPath returns the resolved ?path= parameter, or writes a 400.
func (s *Server) queryPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := r.URL.Query().Get("path")
	if p == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return "", false
	}
	return s.resolvePath(p), true
}

func (s *Server) handleFileRead(w http.ResponseWriter, r *http.Request) {
	path, ok := s.queryPath(w, r)
	if !ok {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	if fi.IsDir() {
		writeError(w, http.StatusBadRequest, "path is a directory")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	_, _ = io.Copy(w, f)
}

// handleFileWrite writes the request body to path atomically, creating parent
// directories as needed.
func (s *Server) handleFileWrite(w http.ResponseWriter, r *http.Request) {
	path, ok := s.queryPath(w, r)
	if !ok {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".envd-upload-*")
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename

	n, err := io.Copy(tmp, http.MaxBytesReader(w, r.Body, maxUpload))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("write: %v", err))
		return
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "size": n})
}

func (s *Server) handleFileRemove(w http.ResponseWriter, r *http.Request) {
	path, ok := s.queryPath(w, r)
	if !ok {
		return
	}
	if _, err := os.Lstat(path); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	if err := os.RemoveAll(path); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleFileList(w http.ResponseWriter, r *http.Request) {
	path, ok := s.queryPath(w, r)
	if !ok {
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	list := make([]fileInfo, 0, len(entries))
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue // removed between ReadDir and Info
		}
		list = append(list, newFileInfo(filepath.Join(path, e.Name()), fi))
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	path, ok := s.queryPath(w, r)
	if !ok {
		return
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path})
}

// handlePortProxy forwards /port/{port}/{path...} to a server listening on
// localhost inside the sandbox. This is how preview URLs reach user apps
// without exposing the sandbox network. WebSocket upgrades pass through.
func (s *Server) handlePortProxy(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		writeError(w, http.StatusBadRequest, "invalid port")
		return
	}
	target := &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port)}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = "/" + pr.In.PathValue("path")
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Del(TokenHeader)
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("nothing is listening on port %d in the sandbox", port))
		},
	}
	proxy.ServeHTTP(w, r)
}
