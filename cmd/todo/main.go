// Command todo manages a global todo list in p1/p2/p3 priority buckets.
package main

import (
	"os"

	"github.com/ooshka/tooling/internal/todo"
)

func main() {
	os.Exit(todo.Main(os.Args[1:], todo.Env{Getenv: os.Getenv, Stdout: os.Stdout, Stderr: os.Stderr}))
}
