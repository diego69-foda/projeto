//go:build windows

package main

import "syscall"

// setupConsole coloca o console em UTF-8 para exibir acentos corretamente no cmd.exe/PowerShell.
func setupConsole() {
	syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleOutputCP").Call(65001)
}
