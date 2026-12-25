package main

import (
	"flag"
	"fmt"
	"os"
	"runtime/debug"

	"github.com/duxet/dcum/internal/app"
	"github.com/duxet/dcum/internal/cli"
)

// version is set by release builds; see .goreleaser.yaml.
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	webUI := flag.Bool("web", false, "serve the web UI instead of starting the terminal UI")
	listen := flag.String("listen", "127.0.0.1:8080", "address the web UI listens on")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "Usage:\n  dcum [flags]\n        start the terminal UI, or the web UI with --web\n%s\nFlags:\n", cli.Usage)
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Println("dcum", buildVersion())
		return
	}

	if flag.NArg() > 0 {
		if flag.NFlag() > 0 {
			fmt.Fprintf(os.Stderr, "Error: put the flags of %s after it\n", flag.Arg(0))
			os.Exit(2)
		}
		os.Exit(cli.Run(flag.Args(), os.Stdout, os.Stderr))
	}

	if err := app.Run(app.Options{Web: *webUI, Listen: *listen}); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// buildVersion returns the release version, or for other builds, such as
// with go install, the module version Go recorded.
func buildVersion() string {
	if version == "dev" {
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
	}
	return version
}
