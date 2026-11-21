package main

import (
	"os"

	"github.com/ekroon/voicetune/internal/cli"
)

var version = "0.1.0"

func main() {
	os.Exit(cli.Run(os.Args[1:], version, os.Stdin, os.Stdout, os.Stderr))
}
