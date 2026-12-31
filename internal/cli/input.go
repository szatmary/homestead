package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/term"
)

// readLine reads one line of standard input, without its line ending: what
// the user answered for what. A last line with no line ending counts; input
// that ends before any line is an error that says what was asked for.
func (c *invocation) readLine(what string) (string, error) {
	line, err := c.in.ReadString('\n')
	switch {
	case errors.Is(err, io.EOF) && line == "":
		return "", fmt.Errorf("standard input ended before %s", what)
	case err != nil && !errors.Is(err, io.EOF):
		return "", fmt.Errorf("read %s from standard input: %w", what, err)
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
}

// ask asks question, and reports whether the answer, to what, is yes.
func (c *invocation) ask(question, what string) (bool, error) {
	fmt.Fprint(c.out, question+" [y/N] ")
	reply, err := c.readLine("the answer to " + what)
	if err != nil {
		return false, err
	}
	reply = strings.ToLower(reply)
	return reply == "y" || reply == "yes", nil
}

// readHidden prints prompt, and reads one line that is not to be shown,
// what: from a terminal, with echo off; otherwise as readLine reads it.
func (c *invocation) readHidden(prompt, what string) (string, error) {
	fmt.Fprint(c.out, prompt)
	if !c.env.IsTerminal {
		return c.readLine(what)
	}
	terminal, ok := c.stdin.(interface{ Fd() uintptr })
	if !ok {
		return "", fmt.Errorf("cli: Env.IsTerminal says standard input is a terminal, but it is a %T, which has no file descriptor to turn echo off on", c.stdin)
	}
	line, err := term.ReadPassword(int(terminal.Fd()))
	fmt.Fprintln(c.out) // the Enter that ended the line was not echoed
	if err != nil {
		return "", fmt.Errorf("read %s from the terminal: %w", what, err)
	}
	return string(line), nil
}

// readValue reads a secret's value, what: from a terminal, one line, with
// echo off, after prompt; otherwise every byte of standard input, as it is.
func (c *invocation) readValue(prompt, what string) ([]byte, error) {
	if c.env.IsTerminal {
		line, err := c.readHidden(prompt, what)
		return []byte(line), err
	}
	value, err := io.ReadAll(c.in)
	if err != nil {
		return nil, fmt.Errorf("read %s from standard input: %w", what, err)
	}
	return value, nil
}
