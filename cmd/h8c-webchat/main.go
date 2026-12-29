package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Hebi8/h8c-webchat/internal/buildinfo"
	"github.com/Hebi8/h8c-webchat/internal/config"
	"github.com/Hebi8/h8c-webchat/internal/daemon"
	"github.com/Hebi8/h8c-webchat/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "h8c-webchat:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return nil
	}

	if args[0] == "version" || args[0] == "--version" || args[0] == "-v" {
		return cmdVersion(args[1:], stdout)
	}

	paths, err := config.Resolve()
	if err != nil {
		return err
	}

	switch args[0] {
	case "daemon", "serve":
		return cmdDaemon(ctx, paths, args[1:], stdout)
	case "service":
		return cmdService(ctx, paths, args[1:], stdout)
	case "status":
		return cmdStatus(ctx, paths, args[1:], stdout)
	case "pair":
		return cmdPair(ctx, paths, args[1:], stdout)
	case "pull":
		return cmdPull(ctx, paths, args[1:], stdout)
	default:
		return fmt.Errorf("unknown subcommand %q (run `h8c-webchat help`)", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `h8c-webchat - Browser WebChat capture sidecar for hebi8XC (h8c)

Usage:
  h8c-webchat version         [--json]
  h8c-webchat daemon          [--listen 127.0.0.1:17890] [--print-token] [--json]
  h8c-webchat service         <install|uninstall|start|stop|status> [--listen 127.0.0.1:17890] [--json]
  h8c-webchat status          [--listen 127.0.0.1:17890] [--json]
  h8c-webchat pair            [--browser ID] [--reveal-ext] [--no-open] [--listen 127.0.0.1:17890] [--json]
  h8c-webchat pull            [--provider gemini|chatgpt|claude] [--listen 127.0.0.1:17890] [--json]
`)
}

func cmdVersion(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	info := buildinfo.Read()
	if *asJSON {
		return writeJSON(stdout, info)
	}
	fmt.Fprintf(stdout, "h8c-webchat %s\ncommit %s\n", info.Version, info.Commit)
	return nil
}

func resolveListenFlag(listen, addr string) string {
	if listen != "" {
		return listen
	}
	if addr != "" {
		return addr
	}
	return config.DefaultListen
}

func cmdDaemon(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "loopback listen address (default 127.0.0.1:17890)")
	addr := fs.String("addr", "", "alias for --listen")
	printToken := fs.Bool("print-token", false, "print pairing token / JSON and exit")
	asJSON := fs.Bool("json", false, "output JSON when used with --print-token")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(resolveListenFlag(*listen, *addr))
	if err != nil {
		return err
	}
	token, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		return err
	}
	if *printToken {
		if *asJSON {
			return writeJSON(stdout, map[string]string{
				"endpoint": "http://" + cleanAddr,
				"token":    token,
			})
		}
		fmt.Fprintln(stdout, token)
		return nil
	}

	db, err := store.Open(paths.DBFile)
	if err != nil {
		return err
	}
	defer db.Close()

	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:   cleanAddr,
		Paths:        paths,
		Store:        db,
		PairingToken: token,
	})
	if err != nil {
		return err
	}
	baseURL, errCh, err := srv.Start(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "h8c-webchat daemon listening on %s (token: %s)\n", baseURL, paths.TokenFile)
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
