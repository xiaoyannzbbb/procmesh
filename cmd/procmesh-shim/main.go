package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/xiaoyannzbbb/procmesh/internal/shim"
	"github.com/xiaoyannzbbb/procmesh/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("procmesh-shim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print version and exit")
	socket := fs.String("socket", "", "unix socket path (required)")
	instanceID := fs.String("instance-id", "", "instance id (required)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version.Agent)
		return 0
	}
	if *socket == "" || *instanceID == "" {
		fmt.Fprintln(stderr, "--socket and --instance-id are required")
		return 2
	}
	if err := shim.Serve(context.Background(), *socket); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
