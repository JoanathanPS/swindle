// Command workpool-agent lets this machine work for a coordinator.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/JoanathanPS/swindle/internal/agent"
	"github.com/JoanathanPS/swindle/internal/ollama"
)

const usage = `workpool-agent: let this machine's Ollama work for a workpool

Usage:
  workpool-agent join --server URL --token TOKEN [flags]   connect this machine once
  workpool-agent run [flags]                               work until stopped
  workpool-agent status [flags]                            check this machine's setup
  workpool-agent version

The agent only makes outgoing connections. It opens no port.
Config: %s (change with --config FILE)
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "help"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	fl := flag.NewFlagSet(cmd, flag.ContinueOnError)
	path := fl.String("config", agent.DefaultPath(), "config `file`")
	insecure := fl.Bool("insecure", false, "allow plain http:// to a public address (not recommended)")
	switch cmd {
	case "join":
		return join(fl, args, path, insecure)
	case "run":
		return work(fl, args, path, insecure)
	case "status":
		if err := fl.Parse(args); err != nil {
			return err
		}
		return status(*path)
	case "version":
		fmt.Println("workpool-agent", agent.Version)
		return nil
	case "help", "-h", "--help":
		fmt.Printf(usage, agent.DefaultPath())
		return nil
	default:
		return fmt.Errorf("unknown command %q; run \"workpool-agent help\"", cmd)
	}
}

func join(fl *flag.FlagSet, args []string, path *string, insecure *bool) error {
	host, _ := os.Hostname()
	server := fl.String("server", "", "coordinator `URL`, for example https://pool.example.com")
	token := fl.String("token", "", "join `token` from \"workpool-server token create\" or the dashboard")
	name := fl.String("name", host, "name shown in the dashboard")
	pull := fl.Bool("allow-pull", false, "let the coordinator download models to this machine")
	ollamaURL := fl.String("ollama-url", ollama.DefaultURL, "where Ollama listens on this machine")
	force := fl.Bool("force", false, "replace an existing config")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *server == "" || *token == "" {
		return errors.New("--server and --token are both needed")
	}
	if _, err := os.Stat(*path); err == nil && !*force {
		return fmt.Errorf("this machine has joined already (%s); pass --force to replace that", *path)
	}
	if _, err := ollama.New(*ollamaURL, false); err != nil {
		return err
	}
	base, warning, err := agent.CheckServer(*server, *insecure)
	if err != nil {
		return err
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", warning)
	}
	cfg, err := agent.Join(context.Background(), base, *token, *name)
	if err != nil {
		return err
	}
	cfg.AllowPull, cfg.OllamaURL = *pull, *ollamaURL
	if err := cfg.Save(*path); err != nil {
		return fmt.Errorf("joined, but the config could not be saved, so join again with a new token: %w", err)
	}
	fmt.Printf("Joined as %q. Config: %s\nStart working with: workpool-agent run\n", cfg.Name, *path)
	return nil
}

func work(fl *flag.FlagSet, args []string, path *string, insecure *bool) error {
	unsafeOllama := fl.Bool("unsafe-ollama", false, "accept an Ollama that other machines can reach (not recommended)")
	jsonLog := fl.Bool("log-json", false, "log as JSON")
	if err := fl.Parse(args); err != nil {
		return err
	}
	cfg, err := agent.Load(*path)
	if err != nil {
		return err
	}
	base, warning, err := agent.CheckServer(cfg.Server, *insecure)
	if err != nil {
		return err
	}
	oc, err := ollama.New(cfg.OllamaURL, *unsafeOllama)
	if err != nil {
		return err
	}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, nil)
	if *jsonLog {
		h = slog.NewJSONHandler(os.Stderr, nil)
	}
	log := slog.New(h)
	if warning != "" {
		log.Warn(warning)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := agent.New(*cfg, base, oc, log)
	a.AllowExposed = *unsafeOllama
	if err := a.Preflight(ctx); err != nil {
		return err
	}
	log.Info("agent starting", "version", agent.Version, "name", cfg.Name, "server", cfg.Server)
	return a.Run(ctx)
}

func status(path string) error {
	cfg, err := agent.Load(path)
	if err != nil {
		return err
	}
	fmt.Printf("Name:         %s\nConfig:       %s\nCoordinator:  %s", cfg.Name, path, cfg.Server)
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	bad := false
	check := func(err error) string {
		if err != nil {
			bad = true
			return "  PROBLEM: " + err.Error()
		}
		return "  ok"
	}
	fmt.Println(check(func() error {
		base, _, err := agent.CheckServer(cfg.Server, true)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("/healthz").String(), nil)
		if err != nil {
			return err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("answered HTTP %d", res.StatusCode)
		}
		return nil
	}()))
	oc, err := ollama.New(cfg.OllamaURL, true)
	if err != nil {
		return err
	}
	models, err := oc.Models(ctx)
	fmt.Printf("Ollama:       %s%s\n", cfg.OllamaURL, check(err))
	for _, m := range models {
		loaded := ""
		if m.LoadedBytes > 0 {
			loaded = ", loaded"
		}
		fmt.Printf("  %-28s %.1f GB on disk%s\n", m.Name, float64(m.SizeBytes)/(1<<30), loaded)
	}
	if addr := oc.Exposed(ctx); addr != "" {
		fmt.Println("Exposure:    " + check(fmt.Errorf("Ollama can be reached by other machines on %s", addr)))
	} else {
		fmt.Println("Exposure:     only this machine can reach Ollama")
	}
	if total, free, err := agent.RAM(); err == nil {
		fmt.Printf("RAM:          %.1f GB free of %.1f GB\n", float64(free)/(1<<30), float64(total)/(1<<30))
	}
	if bad {
		return errors.New("something needs attention, see above")
	}
	return nil
}
