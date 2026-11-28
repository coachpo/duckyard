package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"duckyard/internal/apppackage"
)

// validate checks a marketplace before it is published. It exits 0 when the
// marketplace is valid, 1 when it has problems, and 2 when it cannot be
// checked; with status 2 nothing is written to stdout.
func validate(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("duckyard-server validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	asJSON := flags.Bool("json", false, "print the result as JSON")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: duckyard-server validate [--json] <marketplace directory or marketplace.yaml>")
		flags.PrintDefaults()
	}
	var paths []string
	for {
		if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
			return 0
		} else if err != nil {
			return 2
		}
		if flags.NArg() == 0 {
			break
		}
		paths, args = append(paths, flags.Arg(0)), flags.Args()[1:]
	}
	if len(paths) != 1 {
		flags.Usage()
		return 2
	}
	root := paths[0]
	if filepath.Base(root) == "marketplace.yaml" {
		root = filepath.Dir(root)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		fmt.Fprintf(stderr, "%s is not a marketplace directory or its marketplace.yaml\n", paths[0])
		return 2
	}

	err := apppackage.ValidateMarketplace(root)
	problems := apppackage.Problems{}
	if err != nil && !errors.As(err, &problems) {
		fmt.Fprintln(stderr, "Unexpected error during validation:", err)
		return 2
	}
	if *asJSON {
		json.NewEncoder(stdout).Encode(struct {
			Valid    bool                `json:"valid"`
			Problems apppackage.Problems `json:"problems"`
		}{len(problems) == 0, problems})
	} else {
		for _, problem := range problems {
			fmt.Fprintln(stdout, problem.Error())
		}
		if len(problems) == 0 {
			fmt.Fprintln(stdout, "Validation passed")
		} else {
			fmt.Fprintln(stdout, "Validation failed")
		}
	}
	if len(problems) > 0 {
		return 1
	}
	return 0
}
