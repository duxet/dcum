package main

import (
	"flag"
	"fmt"
	"os"
	"runtime/debug"

	"github.com/duxet/dcum/internal/app"
)

// version is set by release builds; see .goreleaser.yaml.
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	webUI := flag.Bool("web", false, "serve the web UI instead of starting the terminal UI")
	listen := flag.String("listen", "127.0.0.1:8080", "address the web UI listens on")
	flag.Parse()

	if *showVersion {
		fmt.Println("dcum", buildVersion())
		return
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
