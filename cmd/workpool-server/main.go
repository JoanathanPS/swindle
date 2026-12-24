// Command workpool-server is the coordinator.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/JoanathanPS/swindle/internal/cloud"
	"github.com/JoanathanPS/swindle/internal/coordinator"
	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/secret"
	"github.com/JoanathanPS/swindle/internal/store"
)

const usage = `workpool-server: one private AI API in front of many machines

Usage:
  workpool-server serve [flags]        run the coordinator (see "serve -h")
  workpool-server key create NAME      make an API key for an app
  workpool-server key list
  workpool-server key revoke ID
  workpool-server token create         make a single-use token for a new worker
  workpool-server worker list
  workpool-server worker revoke ID
  workpool-server admin-key reset      make a new admin key for the dashboard
  workpool-server policy               print the built-in task policy file
  workpool-server version

All commands accept --db FILE (default: %s, or $WORKPOOL_DB).
Every command also works while the coordinator is running.
`

func defaultDB() string {
	if p := os.Getenv("WORKPOOL_DB"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "workpool.db"
	}
	return filepath.Join(dir, "workpool", "server.db")
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Printf(usage, defaultDB())
		return nil
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "version":
		fmt.Println("workpool-server", coordinator.Version)
		return nil
	case "policy":
		_, err := os.Stdout.Write(policy.Default())
		return err
	}
	// Accept --db anywhere, because flag stops at the first plain word.
	db := defaultDB()
	var words []string
	for i := 0; i < len(args); i++ {
		name, val, eq := strings.Cut(args[i], "=")
		switch {
		case name != "--db" && name != "-db":
			words = append(words, args[i])
		case eq:
			db = val
		case i+1 < len(args):
			i++
			db = args[i]
		default:
			return errors.New("--db needs a file name")
		}
	}
	st, err := store.Open(db)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	return manage(st, words)
}

func when(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

func manage(st *store.Store, w []string) error {
	arg := ""
	if len(w) > 2 {
		arg = strings.Join(w[2:], " ")
	}
	cmd := strings.Join(w[:min(len(w), 2)], " ")
	tab := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	defer func() { _ = tab.Flush() }()
	needID := func() error {
		if arg == "" {
			return fmt.Errorf("%q needs an ID; use the matching list command to find it", cmd)
		}
		return nil
	}
	switch cmd {
	case "key create":
		if arg == "" {
			return errors.New("give the key a name, for example: key create lorebook")
		}
		k, plain, err := st.CreateAPIKey(arg)
		if err != nil {
			return err
		}
		fmt.Printf("API key %q (%s). Copy it now, it is not shown again:\n%s\n", k.Name, k.ID, plain)
	case "key list":
		keys, err := st.APIKeys()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(tab, "ID\tNAME\tCREATED\tLAST USED\tREVOKED")
		for _, k := range keys {
			_, _ = fmt.Fprintf(tab, "%s\t%s\t%s\t%s\t%s\n", k.ID, k.Name, when(k.CreatedAt), when(k.LastUsedAt), when(k.RevokedAt))
		}
	case "key revoke":
		if err := needID(); err != nil {
			return err
		}
		return describe(st.RevokeAPIKey(arg), "key")
	case "token create":
		tok, err := st.CreateJoinToken(coordinator.TokenTTL)
		if err != nil {
			return err
		}
		fmt.Printf("Join token, valid once and for %d hours. On the new worker run:\n\n  workpool-agent join --server URL --token %s\n",
			int(coordinator.TokenTTL.Hours()), tok)
	case "worker list":
		ws, err := st.Workers()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(tab, "ID\tNAME\tSYSTEM\tCORES\tRAM\tLAST SEEN\tREVOKED")
		for _, w := range ws {
			_, _ = fmt.Fprintf(tab, "%s\t%s\t%s/%s\t%d\t%.1f GB\t%s\t%s\n", w.ID, w.Name, w.OS, w.Arch, w.CPUCores, float64(w.TotalRAM)/(1<<30), when(w.LastSeenAt), when(w.RevokedAt))
		}
	case "worker revoke":
		if err := needID(); err != nil {
			return err
		}
		return describe(st.RevokeWorker(arg), "worker")
	case "admin-key reset":
		return newAdminKey(st)
	default:
		return fmt.Errorf("unknown command %q; run \"workpool-server help\"", strings.Join(w, " "))
	}
	return nil
}

func describe(err error, what string) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("no active %s with that ID", what)
	}
	if err == nil {
		fmt.Println("Revoked.")
	}
	return err
}

func newAdminKey(st *store.Store) error {
	key := secret.New(secret.AdminKey)
	if err := coordinator.SetAdminKey(st, key); err != nil {
		return err
	}
	fmt.Printf("Admin key for the dashboard. Copy it now, it is not shown again:\n%s\n", key)
	return nil
}

// loadEnv reads KEY=VALUE lines. Variables that are already set win.
func loadEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s line %d is not KEY=VALUE", path, n)
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			if err := os.Setenv(k, v); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func isLoopback(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("--listen %q: %w", addr, err)
	}
	if host == "localhost" {
		return true, nil
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback(), nil
}

func serve(args []string) error {
	cfg := coordinator.DefaultConfig()
	fl := flag.NewFlagSet("serve", flag.ContinueOnError)
	db := fl.String("db", defaultDB(), "database `file`")
	listen := fl.String("listen", "127.0.0.1:8090", "`address` to listen on")
	allowLAN := fl.Bool("allow-lan", false, "allow --listen addresses that other machines can reach")
	cert := fl.String("tls-cert", "", "TLS certificate `file`, turns on HTTPS")
	key := fl.String("tls-key", "", "TLS key `file`")
	policyFile := fl.String("policy", "", "task policy `file` (default: built in, see \"workpool-server policy\")")
	envFile := fl.String("env-file", "", "read settings such as cloud keys from this `file`")
	margin := fl.Int64("ram-margin-mb", cfg.RAMMargin>>20, "free RAM to keep on a worker, on top of the model")
	fl.BoolVar(&cfg.AllowPull, "allow-pull", false, "let workers that agree download missing models")
	fl.DurationVar(&cfg.LiveWait, "live-wait", cfg.LiveWait, "how long live requests wait for a busy worker")
	fl.DurationVar(&cfg.QueueTimeout, "queue-timeout", cfg.QueueTimeout, "when a waiting async job may go to the cloud")
	fl.DurationVar(&cfg.MaxQueueTime, "max-queue-time", cfg.MaxQueueTime, "when a waiting async job fails")
	fl.DurationVar(&cfg.JobTimeout, "job-timeout", cfg.JobTimeout, "longest time for one attempt")
	fl.DurationVar(&cfg.Retention, "retention", cfg.Retention, "how long results of async jobs are kept")
	jsonLog := fl.Bool("log-json", false, "log as JSON")
	fl.BoolVar(&cfg.LogContent, "debug-log-content", false, "log prompts and outputs (private data!)")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fl.Arg(0))
	}
	cfg.RAMMargin = *margin << 20

	loopback, err := isLoopback(*listen)
	if err != nil {
		return err
	}
	if !loopback && !*allowLAN {
		return fmt.Errorf("--listen %s can be reached by other machines. Add --allow-lan if you want that, and read docs/SECURITY.md first", *listen)
	}
	if (*cert == "") != (*key == "") {
		return errors.New("--tls-cert and --tls-key belong together")
	}
	if *envFile != "" {
		if err := loadEnv(*envFile); err != nil {
			return err
		}
	}

	opts := &slog.HandlerOptions{}
	if cfg.LogContent {
		opts.Level = slog.LevelDebug
	}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, opts)
	if *jsonLog {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	log := slog.New(h)

	pol, err := policy.Load(*policyFile)
	if err != nil {
		return err
	}
	providers, err := cloud.FromEnv(os.Getenv)
	if err != nil {
		return err
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if hash, err := st.Setting(coordinator.AdminKeySetting); err != nil {
		return err
	} else if hash == "" {
		if err := newAdminKey(st); err != nil {
			return err
		}
	}

	// Bind first: if another coordinator runs already, its queue must not be touched.
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := coordinator.New(ctx, cfg, st, pol, providers, log)
	if err != nil {
		return err
	}
	scheme := "http"
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		ErrorLog:  slog.NewLogLogger(h, slog.LevelWarn)}
	errc := make(chan error, 1)
	go func() {
		if *cert != "" {
			errc <- hs.ServeTLS(ln, *cert, *key)
		} else {
			errc <- hs.Serve(ln)
		}
	}()
	if *cert != "" {
		scheme = "https"
	} else if !loopback {
		log.Warn("other machines can connect without encryption; prompts and keys can be read on the network. Use --tls-cert or a reverse proxy, see docs/SECURITY.md")
	}
	names := make([]string, 0, len(providers))
	for _, p := range providers {
		names = append(names, fmt.Sprintf("%s (max %d a day)", p.ID(), p.DailyLimit))
	}
	if len(names) == 0 {
		names = []string{"off"}
	}
	if cfg.LogContent {
		log.Warn("prompts and outputs are written to this log")
	}
	log.Info("coordinator ready", "version", coordinator.Version, "url", scheme+"://"+ln.Addr().String(), "dashboard", "/admin", "db", *db, "cloud", strings.Join(names, ", "))

	select {
	case err = <-errc:
	case <-ctx.Done():
		log.Info("stopping; queued jobs are kept")
		err = nil
	}
	stop()
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = hs.Shutdown(sctx)
	_ = hs.Close()
	srv.Wait()
	return err
}
