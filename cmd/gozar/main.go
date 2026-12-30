// Command gozar is a self-hosted edge: reverse proxy, geo-aware DNS and admin
// panel in one binary.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"gozar/internal/api"
	"gozar/internal/store"
)

// version is set by the release build.
var version = "dev"

const usage = `Gozar - self-hosted edge proxy with geo-aware DNS

Usage:
  gozar serve                      run the server
  gozar admin [-user NAME]         create the admin or reset the password (prints a new one)
  gozar admin -user NAME -stdin    the same, reading the password from standard input
  gozar version

Environment (serve):
  GOZAR_DATA    data directory            (default ./data)
  GOZAR_HTTP    visitors, plain HTTP      (default :80)
  GOZAR_HTTPS   visitors, HTTPS           (default :443)
  GOZAR_DNS     DNS addresses, or "auto"  (default auto: port 53 on every public interface; "off" disables)
  GOZAR_PANEL   admin panel, HTTPS        (default :8443)
  GOZAR_DEBUG   1 for verbose logs
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "gozar:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	switch args[0] {
	case "serve":
		level := slog.LevelInfo
		if os.Getenv("GOZAR_DEBUG") == "1" {
			level = slog.LevelDebug
		}
		log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
		slog.SetDefault(log)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serve(ctx, loadConfig(), log)
	case "admin":
		return admin(args[1:], os.Stdin, os.Stdout)
	case "version", "-v", "--version":
		fmt.Println("gozar", version)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q, see: gozar help", args[0])
}

type config struct {
	data, http, https, dns, panel string
}

func loadConfig() config {
	return config{
		data:  env("GOZAR_DATA", "data"),
		http:  env("GOZAR_HTTP", ":80"),
		https: env("GOZAR_HTTPS", ":443"),
		dns:   env("GOZAR_DNS", "auto"),
		panel: env("GOZAR_PANEL", ":8443"),
	}
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func (c config) db() string { return filepath.Join(c.data, "gozar.db") }

// admin creates or resets the panel login. It may run while the server does.
func admin(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("admin", flag.ContinueOnError)
	user := fs.String("user", "admin", "username")
	stdin := fs.Bool("stdin", false, "read the password from standard input")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := strings.TrimSpace(*user)
	if name == "" || len(name) > 64 {
		return errors.New("the username must have 1 to 64 characters")
	}
	password := strings.ToLower(rand.Text()[:20])
	if *stdin {
		raw, err := io.ReadAll(io.LimitReader(in, 1024))
		if err != nil {
			return err
		}
		if password = strings.TrimRight(string(raw), "\r\n"); len([]rune(password)) < 10 {
			return errors.New("the password must have at least 10 characters")
		}
	}
	hash, err := api.HashPassword(password)
	if err != nil {
		return err
	}
	st, err := store.Open(loadConfig().db())
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.SetAdmin(context.Background(), name, hash); err != nil {
		return err
	}
	fmt.Fprintf(out, "username: %s\n", name)
	if !*stdin {
		fmt.Fprintf(out, "password: %s\n", password)
	}
	return nil
}
