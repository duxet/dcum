package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/duxet/dcum/internal/app"
)

func main() {
	webUI := flag.Bool("web", false, "serve the web UI instead of starting the terminal UI")
	listen := flag.String("listen", "127.0.0.1:8080", "address the web UI listens on")
	flag.Parse()

	if err := app.Run(app.Options{Web: *webUI, Listen: *listen}); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
