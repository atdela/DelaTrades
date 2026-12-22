package main

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// hideAppFiles hides the files that MyGo's updater put beside the running
// executable: LICENSE, licenses, Candle.exe (the shim for 0.6.1's users) and
// .mygo-files, the list of them. An update installs every entry of the
// Windows build into the folder of the executable, and those who keep a lone
// DelaTrader.exe on the desktop got them all there, again after each update.
// Hidden, they still ship and the updater still replaces and removes them.
// DelaTrader was OpenBar; the only file left visible is the running exe.
func hideAppFiles() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	dir := filepath.Dir(exe)
	list, err := os.ReadFile(filepath.Join(dir, ".mygo-files"))
	if err != nil {
		return
	}
	names := append(strings.Split(string(list), "\n"), ".mygo-files")
	for _, name := range names {
		name = strings.TrimRight(name, "\r")
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) ||
			strings.EqualFold(name, filepath.Base(exe)) {
			continue
		}
		hideFile(filepath.Join(dir, name))
	}
}

func hideFile(path string) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_HIDDEN != 0 {
		return
	}
	_ = windows.SetFileAttributes(p, attrs|windows.FILE_ATTRIBUTE_HIDDEN)
}
