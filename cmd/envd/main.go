// Command envd is the in-sandbox agent. It is PID 1 in Firecracker VMs and
// the container entrypoint under gVisor.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"sandbox/internal/envd"
)

func main() {
	listen := flag.String("listen", "vsock:49983", "listen address: unix:PATH, vsock:PORT or tcp:HOST:PORT")
	workdir := flag.String("workdir", envd.DefaultWorkdir, "default working directory for commands and relative paths")
	flag.Parse()

	// Only a bare VM init has nothing mounted; container runtimes such as
	// gVisor set up /proc (and the /run/envd bind mount) themselves.
	if _, err := os.Stat("/proc/self"); os.IsNotExist(err) {
		mountBasics()
		if err := loopbackUp(); err != nil {
			log.Printf("envd: bring up lo: %v", err) // preview URLs need 127.0.0.1
		}
	}
	// A VM init starts with no PATH; envd itself needs one to find python3.
	if os.Getenv("PATH") == "" {
		os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	envd.StartReaper()

	ln, err := envd.Listen(*listen)
	if err != nil {
		log.Fatalf("envd: %v", err)
	}
	log.Printf("envd: listening on %s", *listen)
	srv := &http.Server{
		Handler:           envd.New(*workdir),
		ReadHeaderTimeout: 10 * time.Second, // no write timeout: responses stream
	}
	log.Fatal(srv.Serve(ln))
}

// loopbackUp brings up the lo interface, which nothing else does in a VM.
func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// mountBasics mounts the pseudo-filesystems a VM init needs.
func mountBasics() {
	for _, m := range []struct{ source, target, fstype, data string }{
		{"proc", "/proc", "proc", ""},
		{"sysfs", "/sys", "sysfs", ""},
		{"devtmpfs", "/dev", "devtmpfs", ""},
		{"devpts", "/dev/pts", "devpts", "ptmxmode=0666,mode=0620"}, // terminals (PTY sessions)
		{"tmpfs", "/tmp", "tmpfs", ""},
		{"tmpfs", "/run", "tmpfs", ""},
	} {
		_ = os.MkdirAll(m.target, 0o755)
		if err := unix.Mount(m.source, m.target, m.fstype, 0, m.data); err != nil {
			log.Printf("envd: mount %s: %v", m.target, err)
		}
	}
}
