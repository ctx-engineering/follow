package main

import (
	"os"

	"github.com/ctx-engineering/follow/internal/follow"
)

func main() { os.Exit(follow.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
