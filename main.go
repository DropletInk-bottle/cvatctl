package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"cvatctl/internal/cli"
)

// main runs cvatctl until the command completes or receives an interrupt.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.New().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "cvatctl:", err)
		os.Exit(1)
	}
}
