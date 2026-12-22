package pg

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

func dieWithParent(sig syscall.Signal) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: sig}
}

// othersInGroup reports whether our process group has other live members.
func othersInGroup() bool {
	es, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (name) state ppid pgrp ...; the name can contain spaces.
		f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
		if len(f) > 2 && string(f[0]) != "Z" && string(f[2]) == strconv.Itoa(syscall.Getpgrp()) {
			return true
		}
	}
	return false
}

// renameProcess changes the short name that ps and pkill show.
func renameProcess(name string) { os.WriteFile("/proc/self/comm", []byte(name), 0) }

// findPrograms returns processes with the given program name and an argument
// that starts with argPrefix.
func findPrograms(program, argPrefix string) []int {
	es, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil || len(b) == 0 {
			continue
		}
		args := strings.Split(string(b), "\x00")
		if filepath.Base(args[0]) == program && slices.ContainsFunc(args[1:], func(a string) bool { return strings.HasPrefix(a, argPrefix) }) {
			out = append(out, pid)
		}
	}
	return out
}
