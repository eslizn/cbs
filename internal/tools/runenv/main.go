// Command runenv runs a command with extra environment variables, e.g.
//
//	go run ./internal/tools/runenv CGO_ENABLED=1 go test -race ./...
//
// Every leading KEY=VALUE argument becomes an environment override; the
// remaining arguments are the command to run. The exit status of the child
// process is propagated unchanged.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

func main() {
	env, args, err := parse(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "runenv:", err)
		os.Exit(2)
	}
	if err := run(env, args, os.Stdin, os.Stdout, os.Stderr); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "runenv:", err)
		os.Exit(1)
	}
}

// parse splits arguments into leading KEY=VALUE environment overrides and
// the trailing command line.
func parse(args []string) (env, command []string, err error) {
	i := 0
	for ; i < len(args); i++ {
		name, _, ok := strings.Cut(args[i], "=")
		if !ok || name == "" {
			break
		}
		env = append(env, args[i])
	}
	if i == len(args) {
		return nil, nil, fmt.Errorf("no command given")
	}
	return env, args[i:], nil
}

// run executes command with the overrides layered on top of the current
// environment.
func run(env, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
