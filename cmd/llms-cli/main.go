package main

import (
	"os"

	"github.com/TsuranKirill/llms/internal/cli"
)

var version = "5.7.2"

func main() {
	os.Exit(cli.RunUnified(version, os.Args[1:], os.Stdout, os.Stderr))
}
