//go:build !linux

package pg

import "syscall"

// Only Linux can tie a child's life to its parent. Other systems are used for
// development only.
func dieWithParent(syscall.Signal) *syscall.SysProcAttr { return &syscall.SysProcAttr{} }

func othersInGroup() bool { return true }

func renameProcess(string) {}

func findPrograms(string, string) []int { return nil }
