package envd

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// maxWatchedDirs bounds the directories one recursive watch follows.
	maxWatchedDirs = 4096
	// watchKeepalive is how often an idle watch stream sends a keepalive
	// event, so proxies do not close it and dead clients are noticed.
	watchKeepalive = 30 * time.Second

	watchMask = unix.IN_CREATE | unix.IN_MODIFY | unix.IN_DELETE | unix.IN_MOVED_FROM |
		unix.IN_MOVED_TO | unix.IN_ATTRIB | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF
)

var errTooManyDirs = errors.New("too many directories to watch; watch a smaller folder")

// watcher reports changes below one directory using inotify.
type watcher struct {
	root      string
	recursive bool
	fd        int
	file      *os.File         // fd wrapped for the Go poller: Close unblocks Read
	dirs      map[int32]string // watch descriptor -> path relative to root
}

func newWatcher(root string, recursive bool) (*watcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	w := &watcher{root: root, recursive: recursive, fd: fd, file: os.NewFile(uintptr(fd), "inotify"), dirs: map[int32]string{}}
	if err := w.add(""); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

// add watches root/rel and, for a recursive watch, every directory below it.
func (w *watcher) add(rel string) error {
	top := filepath.Join(w.root, rel)
	return filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == top {
				return err
			}
			return nil // vanished or unreadable below the root: skip it
		}
		if !d.IsDir() {
			return nil
		}
		if len(w.dirs) >= maxWatchedDirs {
			return errTooManyDirs
		}
		wd, err := unix.InotifyAddWatch(w.fd, path, watchMask)
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(w.root, path)
		if r == "." {
			r = ""
		}
		w.dirs[int32(wd)] = r
		if !w.recursive {
			return filepath.SkipDir
		}
		return nil
	})
}

func (w *watcher) close() { w.file.Close() }

// fsChange is one reported change; Name is relative to the watched root.
type fsChange struct {
	Op   string // create | write | remove | rename | chmod
	Name string
	Dir  bool
}

// read blocks until changes arrive and returns them. It returns an error once
// the watcher is closed or the watched directory itself is gone.
func (w *watcher) read(buf []byte) ([]fsChange, error) {
	n, err := w.file.Read(buf)
	if err != nil {
		return nil, err
	}
	var out []fsChange
	rootGone := false
	for off := 0; off+unix.SizeofInotifyEvent <= n; {
		wd := int32(binary.NativeEndian.Uint32(buf[off:]))
		mask := binary.NativeEndian.Uint32(buf[off+4:])
		nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
		name := string(trimNUL(buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+nameLen]))
		off += unix.SizeofInotifyEvent + nameLen

		dir, known := w.dirs[wd]
		if !known {
			continue
		}
		if mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_IGNORED) != 0 {
			delete(w.dirs, wd)
			if dir == "" {
				rootGone = true
			}
			continue
		}
		rel := filepath.Join(dir, name)
		isDir := mask&unix.IN_ISDIR != 0
		var op string
		switch {
		case mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
			op = "create"
			if isDir && w.recursive {
				_ = w.add(rel) // best effort: past the limit, new dirs go unwatched
			}
		case mask&unix.IN_MODIFY != 0:
			op = "write"
		case mask&unix.IN_DELETE != 0:
			op = "remove"
		case mask&unix.IN_MOVED_FROM != 0:
			op = "rename"
		case mask&unix.IN_ATTRIB != 0:
			op = "chmod"
		default:
			continue
		}
		// A large write arrives as many IN_MODIFY events; report it once.
		if last := len(out) - 1; last >= 0 && out[last].Op == op && out[last].Name == rel {
			continue
		}
		out = append(out, fsChange{Op: op, Name: rel, Dir: isDir})
	}
	if rootGone {
		return out, os.ErrNotExist
	}
	return out, nil
}

func trimNUL(b []byte) []byte {
	for i, c := range b {
		if c == 0 {
			return b[:i]
		}
	}
	return b
}

// handleFileWatch streams changes below ?path= as NDJSON: a "start" event
// once the watch is active, then "fs" events ({"op","name","dir"}), and
// "keepalive" events while idle. ?recursive=1 includes subdirectories. The
// stream ends when the client disconnects or the directory is removed.
func (s *Server) handleFileWatch(w http.ResponseWriter, r *http.Request) {
	path, ok := s.queryPath(w, r)
	if !ok {
		return
	}
	if fi, err := os.Stat(path); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	} else if !fi.IsDir() {
		writeError(w, http.StatusBadRequest, "path is not a directory")
		return
	}
	watch, err := newWatcher(path, r.URL.Query().Get("recursive") == "1")
	if errors.Is(err, errTooManyDirs) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	} else if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	defer watch.close()
	go func() {
		<-r.Context().Done()
		watch.close() // unblocks read
	}()

	out := newStream(w)
	if out.send(event{Type: "start"}) != nil {
		return
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(watchKeepalive)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if out.send(event{Type: "keepalive"}) != nil {
					watch.close()
					return
				}
			}
		}
	}()

	buf := make([]byte, 64*1024)
	for {
		changes, err := watch.read(buf)
		for _, c := range changes {
			if out.send(event{Type: "fs", Op: c.Op, Name: c.Name, Dir: c.Dir}) != nil {
				return
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				_ = out.send(event{Type: "end", Error: "the watched directory was removed"})
			}
			return
		}
	}
}
