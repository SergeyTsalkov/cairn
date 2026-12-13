package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// PathFromArgs reads the command line of a program whose only argument is
// its config file: "prog path" or "prog -config path", or neither for
// ./config.toml. On a mistake it prints the usage and exits.
func PathFromArgs() string {
	path, err := pathFromArgs(os.Args[0], os.Args[1:], os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		os.Exit(0)
	case err != nil:
		os.Exit(2)
	}
	return path
}

func pathFromArgs(prog string, args []string, out io.Writer) (string, error) {
	fs := flag.NewFlagSet(prog, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() { fmt.Fprintf(out, "usage: %s [config.toml]\n", prog) }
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
	return "config.toml", nil
}
