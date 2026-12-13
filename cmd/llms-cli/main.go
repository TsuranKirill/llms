package main

import (
	"os"

	"github.com/TsuranKirill/llms/internal/cli"
)

var version = "5.0.0"

func main() {
	os.Exit(cli.RunUnified(version, os.Args[1:], os.Stdout, os.Stderr))
}
