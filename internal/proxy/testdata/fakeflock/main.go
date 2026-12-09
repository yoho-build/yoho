// Command fakeflock is the subset of util-linux flock(1) the proxy scripts
// use, with real flock(2) locks, so script tests exclude each other as on a
// Server: `flock [-s|-x] [-n] [-w secs] FD` and
// `flock [-s|-x] [-n] [-w secs] FILE COMMAND [ARGS...]`.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	how := syscall.LOCK_EX
	wait := -1.0
	for len(args) > 0 {
		switch a := args[0]; a {
		case "-s", "--shared":
			how = syscall.LOCK_SH
		case "-x", "--exclusive":
			how = syscall.LOCK_EX
		case "-n", "--nb", "--nonblock":
			wait = 0
		case "-w", "--timeout":
			if len(args) < 2 {
				fail("flock: -w needs a value")
			}
			v, err := strconv.ParseFloat(args[1], 64)
			if err != nil {
				fail("flock: bad timeout " + args[1])
			}
			wait = v
			args = args[1:]
		case "-o", "--close":
		default:
			goto done
		}
		args = args[1:]
	}
done:
	if len(args) == 0 {
		fail("flock: missing fd or file")
	}
	if fd, err := strconv.Atoi(args[0]); err == nil && len(args) == 1 {
		if !lock(fd, how, wait) {
			os.Exit(1)
		}
		return
	}
	f, err := os.OpenFile(args[0], os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		fail("flock: " + err.Error())
	}
	if !lock(int(f.Fd()), how, wait) {
		os.Exit(1)
	}
	cmdArgs := args[1:]
	if len(cmdArgs) >= 2 && (cmdArgs[0] == "-c" || cmdArgs[0] == "--command") {
		cmdArgs = []string{"sh", "-c", cmdArgs[1]}
	}
	if len(cmdArgs) == 0 {
		fail("flock: missing command")
	}
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		os.Exit(0)
	case errors.As(err, &exit):
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			os.Exit(128 + int(ws.Signal()))
		}
		os.Exit(exit.ExitCode())
	default:
		fail("flock: " + err.Error())
	}
}

// lock takes the lock on fd, retrying until wait seconds pass (forever when
// wait is negative).
func lock(fd, how int, wait float64) bool {
	deadline := time.Now().Add(time.Duration(wait * float64(time.Second)))
	for {
		err := syscall.Flock(fd, how|syscall.LOCK_NB)
		if err == nil {
			return true
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			fmt.Fprintln(os.Stderr, "flock:", err)
			return false
		}
		if wait >= 0 && !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(64)
}
