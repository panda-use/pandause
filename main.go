package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/panda-use/pandause/driver"
	"github.com/panda-use/pandause/engine"
	"github.com/panda-use/pandause/external"
	"github.com/panda-use/pandause/graph"
	"github.com/panda-use/pandause/mcpserver"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println(version)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".pandause")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	logs, err := os.OpenFile(filepath.Join(dir, "mcp.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logs.Close()
	if err := logs.Chmod(0o600); err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db := filepath.Join(dir, "graph.db")
	if _, err := os.Stat(db); os.IsNotExist(err) {
		legacy := filepath.Join(home, ".stategraph", "graph.db")
		if _, err := os.Stat(legacy); err == nil {
			db = legacy
		}
	}
	store, err := graph.Open(env(db, "PANDAUSE_DB", "STATEGRAPH_DB"))
	if err != nil {
		return err
	}
	defer store.Close()

	dec, err := external.New(ctx, env("none", "PANDAUSE_DECIDER", "STATEGRAPH_DECIDER"), env("", "PANDAUSE_DECISION_MODEL", "STATEGRAPH_DECISION_MODEL"), "")
	if err != nil {
		slog.Warn("decision provider disabled", "err", err)
	}

	driver.Version = version
	eng := engine.New(store, dec, driver.Open)
	defer driver.CloseSafariPool()
	defer driver.CloseMacOSHelper()
	defer driver.CloseManagedChrome()
	defer eng.CloseAll()

	server := mcpserver.New(eng, store, version)
	return server.Run(ctx, &mcp.StdioTransport{})
}

func env(fallback string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return fallback
}
