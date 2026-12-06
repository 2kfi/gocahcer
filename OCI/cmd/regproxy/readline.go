package main

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// readLine reads one line from r and rejects an empty one.
func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return "", errors.New("password must not be empty")
	}
	return line, nil
}
