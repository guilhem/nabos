package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/guilhem/nabos/services/internal/bootlog"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "dump":
		snapshot, err := bootlog.ReadDisk(args[1])
		if err != nil {
			return err
		}
		return snapshot.Dump(os.Stdout)
	case len(args) == 3 && args[0] == "import":
		snapshot, err := bootlog.ReadDisk(args[1])
		if errors.Is(err, bootlog.ErrUninitialized) {
			return nil
		}
		if err != nil {
			return err
		}
		journal := bootlog.NewJournal(context.Background())
		defer journal.Close()
		return snapshot.Import(args[2], journal)
	case len(args) == 1 && args[0] == "linux":
		return linux("")
	case len(args) == 2 && args[0] == "linux" && (args[1] == "healthy" || args[1] == "unhealthy" || args[1] == "unconfirmed"):
		return linux(args[1])
	default:
		return errors.New("usage: nabos-boot-log dump DISK | import DISK CURSOR | linux [healthy|unhealthy|unconfirmed]")
	}
}

func linux(state string) error {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return err
	}
	journal := bootlog.NewJournal(context.Background())
	defer journal.Close()
	return bootlog.Linux(string(cmdline), state, journal)
}
