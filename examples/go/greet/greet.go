// Package greet says hello.
package greet

import (
	_ "embed"
	"strings"
)

//go:embed greeting.txt
var greeting string

// Greet greets name.
func Greet(name string) string {
	return strings.TrimSpace(greeting) + ", " + name
}
