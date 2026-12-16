package main

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("NIGHTSHIFT_CMD_FAKE_GH") == "1" && len(os.Args) > 1 {
		os.Exit(fakeGHCommand(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeGHCommand(args []string) int {
	if os.Getenv("NIGHTSHIFT_CMD_FAKE_GH_AUTH_FAIL") == "1" {
		if _, err := fmt.Fprint(os.Stderr, "To get started with GitHub CLI, please run:  gh auth login -s codespace\n"); err != nil {
			return 10
		}
		return 4
	}
	if len(args) < 2 || args[0] != "codespace" {
		return 9
	}
	switch args[1] {
	case "list":
		for _, arg := range args {
			if arg == "--json" {
				if _, err := fmt.Fprint(os.Stdout, `[
					{"name":"fake-space-7","displayName":"nsh-demo","repository":"octocat/demo","state":"Available","machineName":"basicLinux32gb"}
				]`); err != nil {
					return 10
				}
				return 0
			}
		}
		if _, err := fmt.Fprint(os.Stdout, `[]`); err != nil {
			return 10
		}
		return 0
	case "stop":
		if len(args) == 4 && args[2] == "--codespace" && args[3] == "fake-space-7" {
			return 0
		}
		return 11
	default:
		return 9
	}
}

func installFakeGH(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(executable, dir+"/gh"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NIGHTSHIFT_CMD_FAKE_GH", "1")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
