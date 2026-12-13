// Package conffile has what Cairn's programs share about their config
// files: finding the file from the command line, and reading TOML strictly.
package conffile

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// PathFromArgs reads the command line of a program whose only argument is
// its config file: "prog path" or "prog -config path", or neither for
// defaultPath. On a mistake it prints the usage and exits.
func PathFromArgs(defaultPath string) string {
	path, err := pathFromArgs(os.Args[0], os.Args[1:], defaultPath, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		os.Exit(0)
	case err != nil:
		os.Exit(2)
	}
	return path
}

func pathFromArgs(prog string, args []string, defaultPath string, out io.Writer) (string, error) {
	fs := flag.NewFlagSet(prog, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() { fmt.Fprintf(out, "usage: %s [%s]\n", prog, defaultPath) }
	path := fs.String("config", "", "path to config file")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() > 1 || (fs.NArg() == 1 && *path != "") {
		err := errors.New("give just one config file")
		fmt.Fprintln(out, err)
		fs.Usage()
		return "", err
	}
	switch {
	case fs.NArg() == 1:
		return fs.Arg(0), nil
	case *path != "":
		return *path, nil
	}
	return defaultPath, nil
}
