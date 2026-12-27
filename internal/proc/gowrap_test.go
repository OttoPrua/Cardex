package proc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteGoWrapWindows(t *testing.T) {
	dir := t.TempDir()
	const exe = `C:\Program Files\O'Brien & Co\cardex.exe`
	if err := writeGoWrap(dir, exe, goWrapExactObjectsArg, "windows"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want string
	}{
		{"go.cmd", "@echo off\r\n" + `"C:\Program Files\O'Brien & Co\cardex.exe" ` + goWrapExactObjectsArg + " %*\r\n"},
		{"go", "#!/bin/sh\n" + `exec 'C:/Program Files/O'\''Brien & Co/cardex.exe' ` + goWrapExactObjectsArg + ` "$@"` + "\n"},
	} {
		got, err := os.ReadFile(filepath.Join(dir, tc.name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestGoCommand(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"test"}, "test"},
		{[]string{"test", "./..."}, "test"},
		{[]string{"-C", "/tmp/mod", "test", "-count=1"}, "test"},
		{[]string{"-C=/tmp/mod", "test"}, "test"},
		{[]string{"--C", "/tmp/mod", "build"}, "build"},
		{[]string{"help", "test"}, "help"},
		{[]string{"-n", "test"}, ""},
		{nil, ""},
	}
	for _, tc := range cases {
		if got, _ := goCommand(tc.args); got != tc.want {
			t.Errorf("goCommand(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
