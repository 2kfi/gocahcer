package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/term"
)

// readPassword reads a secret from the terminal without echoing it.
//
// A password typed on the command line ends up in shell history and in the
// process table, so it is read interactively where possible. ReadPassword also
// handles restoring the terminal afterwards, which a hand-rolled version is
// easy to get wrong and leaves the user's shell with echo disabled.
func readPassword() (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		// No controlling terminal: a script, a container build, or CI. Fall
		// back to plain stdin with a warning rather than refusing to work.
		fmt.Fprintln(os.Stderr, "note: no terminal available, reading the password from stdin")
		return readLine(os.Stdin)
	}
	defer tty.Close()

	raw, err := term.ReadPassword(int(tty.Fd()))
	if err != nil {
		fmt.Fprintln(os.Stderr)
		return readLine(tty)
	}
	fmt.Fprintln(os.Stderr)

	if len(raw) == 0 {
		return "", errors.New("password must not be empty")
	}
	return string(raw), nil
}
