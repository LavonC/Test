package main

import (
	"fmt"
	"strings"
)

// splitConsoleArgs supports single- and double-quoted arguments, so source and
// stdin file paths may contain spaces. It intentionally does not execute shell
// expansions; this is only a parser for the UniCompute interactive CLI.
func splitConsoleArgs(line string) ([]string, error) {
	var args []string
	var current strings.Builder
	var quote rune
	inToken := false

	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if quote != 0 {
			// Allow escaped backslashes and escaped matching quotes inside quotes
			// without stripping ordinary Windows path separators like C:\Users\name.
			if r == '\\' && i+1 < len(runes) {
				next := runes[i+1]
				if next == '\\' || next == quote {
					current.WriteRune(next)
					i++
					inToken = true
					continue
				}
			}
			if r == quote {
				quote = 0
				inToken = true
				continue
			}
			current.WriteRune(r)
			inToken = true
			continue
		}

		switch r {
		case '\'', '"':
			quote = r
			inToken = true
		case ' ', '\t', '\r', '\n':
			if inToken {
				args = append(args, current.String())
				current.Reset()
				inToken = false
			}
		default:
			current.WriteRune(r)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unclosed %c quote", quote)
	}
	if inToken {
		args = append(args, current.String())
	}
	return args, nil
}

// splitCommandAndRemainder parses up to headCount tokens using splitConsoleArgs
// quoting rules and returns the rest of the line verbatim (trimmed of outer
// whitespace) so commands like exec, shell, and stream preserve quotes.
func splitCommandAndRemainder(line string, headCount int) ([]string, string, error) {
	if headCount <= 0 {
		return nil, strings.TrimSpace(line), nil
	}

	var head []string
	var current strings.Builder
	var quote rune
	inToken := false

	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if quote != 0 {
			if r == '\\' && i+1 < len(runes) {
				next := runes[i+1]
				if next == '\\' || next == quote {
					current.WriteRune(next)
					i++
					inToken = true
					continue
				}
			}
			if r == quote {
				quote = 0
				inToken = true
				continue
			}
			current.WriteRune(r)
			inToken = true
			continue
		}

		switch r {
		case '\'', '"':
			quote = r
			inToken = true
		case ' ', '\t', '\r', '\n':
			if inToken {
				head = append(head, current.String())
				current.Reset()
				inToken = false
				if len(head) == headCount {
					return head, strings.TrimSpace(string(runes[i+1:])), nil
				}
			}
		default:
			current.WriteRune(r)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, "", fmt.Errorf("unclosed %c quote", quote)
	}
	if inToken {
		head = append(head, current.String())
	}
	return head, "", nil
}
