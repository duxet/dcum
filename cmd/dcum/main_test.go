package main

import (
	"flag"
	"io"
	"os"
	"testing"
)

func TestVersionFlag(t *testing.T) {
	oldArgs, oldFlags, oldStdout, oldVersion := os.Args, flag.CommandLine, os.Stdout, version
	t.Cleanup(func() {
		os.Args, flag.CommandLine, os.Stdout, version = oldArgs, oldFlags, oldStdout, oldVersion
	})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	os.Args = []string{"dcum", "--version"}
	flag.CommandLine = flag.NewFlagSet("dcum", flag.ContinueOnError)
	os.Stdout = w
	version = "1.2.3" // as release builds set it
	main()
	w.Close()

	printed, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if want := "dcum 1.2.3\n"; string(printed) != want {
		t.Errorf("printed %q, want %q", printed, want)
	}
}
