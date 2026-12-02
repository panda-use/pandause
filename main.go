package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wileai/stategraph-mcp/driver"
	"github.com/wileai/stategraph-mcp/engine"
	"github.com/wileai/stategraph-mcp/external"
	"github.com/wileai/stategraph-mcp/graph"
	"github.com/wileai/stategraph-mcp/mcpserver"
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
	dir := filepath.Join(home, ".stategraph")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	logs, err := os.OpenFile(filepath.Join(dir, "mcp.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer logs.Close()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := graph.Open(env(filepath.Join(dir, "graph.db"), "PANDAUSE_DB", "STATEGRAPH_DB"))
	if err != nil {
		return err
	}
	defer store.Close()

	dec, err := external.New(ctx, env("", "PANDAUSE_DECIDER", "STATEGRAPH_DECIDER"), env("", "PANDAUSE_DECISION_MODEL", "STATEGRAPH_DECISION_MODEL"), "")
	if err != nil {
		slog.Warn("decision provider disabled", "err", err)
	}

	eng := engine.New(store, dec, driver.Open)
	defer driver.CloseSafariPool()
	defer driver.CloseMacOSHelper()
	defer driver.CloseManagedChrome()
	defer eng.CloseAll()

	server := mcpserver.New(eng, store)
	return server.Run(ctx, &mcp.StdioTransport{})
}

func env(fallback string, keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return fallback
}
