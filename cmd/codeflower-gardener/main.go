// Command codeflower-gardener runs coding agents on a GitHub repository from
// GitHub Actions: scheduled tasks, labelled issues and follow-ups on its pull
// requests, with the agent in the code flower sandbox.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/lutrarutra/codeflower-gardener/cli"
)

// version is set at build time (-ldflags "-X main.version=..."); go install
// reports the module's version instead.
var version = ""

func versionString() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "dev"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.New(versionString()).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "codeflower-gardener:", err)
		os.Exit(1)
	}
}
