// Command unoom finds Kubernetes containers killed by, or living at, their memory limits; see internal/cli
// for the commands.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/quenchworks/unoom/src/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx)
	stop()
	os.Exit(code)
}
