// Command sandboxd is the control plane: the API that SDKs talk to. It runs
// sandboxes through a runtime driver (gVisor today, Firecracker later).
//
// Every flag can also be set with an environment variable, e.g. -api-keys
// is SANDBOXD_API_KEYS (comma-separated). Prefer the variable for secrets.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sandbox/internal/api"
	"sandbox/internal/sandboxrt"
	"sandbox/internal/sandboxrt/firecracker"
	"sandbox/internal/sandboxrt/gvisor"
	"sandbox/internal/store"
)

func main() {
	fs := flag.NewFlagSet("sandboxd", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8080", "HTTP listen address (put Caddy in front for TLS)")
	apiKeys := fs.String("api-keys", "", "comma-separated API keys (prefer SANDBOXD_API_KEYS)")
	domain := fs.String("domain", "", "API domain; preview URLs are <port>-<id>.<domain>")
	runtimeName := fs.String("runtime", "gvisor", "sandbox runtime: gvisor (no KVM needed) or firecracker (needs /dev/kvm)")
	fcBin := fs.String("firecracker", "/usr/local/bin/firecracker", "firecracker binary (runtime=firecracker)")
	fcKernel := fs.String("kernel", "/usr/local/lib/sandboxd/vmlinux", "guest kernel (runtime=firecracker)")
	dataDir := fs.String("data-dir", "/var/lib/sandboxd", "state directory")
	templatesDir := fs.String("templates-dir", "", "templates directory (default <data-dir>/templates)")
	envdPath := fs.String("envd", "/usr/local/lib/sandboxd/envd", "envd binary mounted into sandboxes")
	runsc := fs.String("runsc", "/usr/local/bin/runsc", "runsc binary")
	platform := fs.String("platform", "systrap", "gVisor platform: systrap (no KVM) or kvm")
	network := fs.String("network", "none", "sandbox network: none, isolated (internet via NAT; root) or host (development only)")
	netHelper := fs.String("net-helper", "/usr/local/lib/sandboxd/sandbox-net", "script that sets up isolated networking")
	dns := fs.String("dns", "1.1.1.1,8.8.8.8", "comma-separated DNS servers for sandboxes")
	defaultTemplate := fs.String("default-template", "code-interpreter", "template used when none is given")
	defaultTimeout := fs.Duration("default-timeout", 5*time.Minute, "sandbox lifetime when none is given")
	maxTimeout := fs.Duration("max-timeout", time.Hour, "longest allowed sandbox lifetime")
	maxSandboxes := fs.Int("max-sandboxes", 2, "maximum concurrent sandboxes")
	vcpus := fs.Int("vcpus", 1, "vCPUs per sandbox (needs root/cgroups)")
	memory := fs.Int("memory-mib", 1024, "memory per sandbox in MiB (needs root/cgroups)")
	dbPath := fs.String("db", "", "web-app database (default <data-dir>/sandboxd.db); \"off\" disables the web app")
	signupCode := fs.String("signup-code", "", "invite code required to sign up (prefer SANDBOXD_SIGNUP_CODE); empty = open signup")
	secureCookies := fs.Bool("secure-cookies", true, "mark login cookies Secure (keep on behind HTTPS)")
	fs.VisitAll(func(f *flag.Flag) {
		env := "SANDBOXD_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := os.LookupEnv(env); ok {
			_ = f.Value.Set(v)
		}
	})
	_ = fs.Parse(os.Args[1:])

	var keys []string
	if strings.TrimSpace(*apiKeys) != "" {
		keys = strings.Split(*apiKeys, ",")
	}
	if *templatesDir == "" {
		*templatesDir = filepath.Join(*dataDir, "templates")
	}

	var (
		rt  sandboxrt.Runtime
		err error
	)
	switch *runtimeName {
	case "gvisor":
		rt, err = gvisor.New(gvisor.Config{
			Runsc:        *runsc,
			StateDir:     filepath.Join(*dataDir, "runsc"),
			DataDir:      filepath.Join(*dataDir, "sandboxes"),
			TemplatesDir: *templatesDir,
			Envd:         *envdPath,
			Platform:     *platform,
			Network:      *network,
			NetHelper:    *netHelper,
			DNS:          strings.Split(*dns, ","),
			Rootless:     os.Geteuid() != 0,
		})
	case "firecracker":
		rt, err = firecracker.New(firecracker.Config{
			Firecracker:  *fcBin,
			Kernel:       *fcKernel,
			TemplatesDir: *templatesDir,
			DataDir:      filepath.Join(*dataDir, "firecracker"),
			VCPUs:        *vcpus,
			MemoryMiB:    *memory,
		})
	default:
		err = fmt.Errorf("unknown runtime %q", *runtimeName)
	}
	if err != nil {
		log.Fatalf("sandboxd: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	if err := rt.Cleanup(ctx); err != nil {
		log.Printf("sandboxd: cleanup of previous sandboxes: %v", err)
	}
	cancel()
	templates, _ := rt.Templates()
	log.Printf("sandboxd: runtime %s, templates %v, max %d sandboxes", rt.Name(), templates, *maxSandboxes)

	var db *store.Store
	if *dbPath != "off" {
		if *dbPath == "" {
			*dbPath = filepath.Join(*dataDir, "sandboxd.db")
		}
		if db, err = store.Open(*dbPath); err != nil {
			log.Fatalf("sandboxd: %v", err)
		}
		defer db.Close()
		// Sandboxes from a previous run were destroyed by Cleanup above.
		if err := db.EndAllOpen("restart", time.Now()); err != nil {
			log.Printf("sandboxd: close stale usage records: %v", err)
		}
		log.Printf("sandboxd: web app enabled (database %s, signup %s)", *dbPath,
			map[bool]string{true: "needs invite code", false: "open"}[*signupCode != ""])
	} else if len(keys) == 0 {
		log.Fatal("sandboxd: no API keys and no web app: set SANDBOXD_API_KEYS or enable -db")
	}

	srv := api.New(api.Config{
		APIKeys:         keys,
		Domain:          *domain,
		DefaultTemplate: *defaultTemplate,
		DefaultTimeout:  *defaultTimeout,
		MaxTimeout:      *maxTimeout,
		MaxSandboxes:    *maxSandboxes,
		VCPUs:           *vcpus,
		MemoryMiB:       *memory,
		Store:           db,
		SignupCode:      *signupCode,
		SecureCookies:   *secureCookies,
	}, rt)
	httpSrv := &http.Server{Addr: *listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		log.Print("sandboxd: shutting down, destroying sandboxes")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	log.Printf("sandboxd: listening on %s", *listen)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("sandboxd: %v", err)
	}
	srv.Close()
}
