package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// Not parallel: it swaps os.Args, os.Stdout and the build stamps.
func TestVersionFlagPrintsVersionAndCommit(t *testing.T) {
	defer func(args []string, out *os.File, v, c string) {
		os.Args, os.Stdout, version, commit = args, out, v, c
	}(os.Args, os.Stdout, version, commit)
	version, commit = "9.9.9-test", "abc1234"

	for _, arg := range []string{"version", "--version"} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Args, os.Stdout = []string{"tb", arg}, w
		main()
		w.Close()
		out, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"thunderbird-cli 9.9.9-test", "commit: abc1234"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("tb %s printed %q, want it to contain %q", arg, out, want)
			}
		}
	}
}
