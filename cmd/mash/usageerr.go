package main

import (
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
)

// Every usage error of mash is `error: <what>` and the help of the verb the person was in, exit 2 (ADR 0242, and the
// same shape as mashctl): an unknown flag names the flag only, an unknown command or a stray argument is named unless
// it is long or looks like a secret.

// unknownTop is the error for a first word that is no command: a flag that does not exist, or a command that does not.
// With a flag the hint is the help of the first command among the arguments, else mash's own.
func unknownTop(args []string) *cliframe.Error {
	if strings.HasPrefix(args[0], "-") && args[0] != "-" {
		return cmdcore.UnknownFlag(args[0]).WithHint(verbHint(args))
	}
	if args[0] == "-" {
		return cmdcore.UnknownWord("argument", args[0]).WithHint("mash --help")
	}
	return cmdcore.UnknownWord("command", args[0]).WithHint("mash --help")
}

// keyUsage is the error for a word after `mash key` that is not a command of it.
func keyUsage(w string) *cliframe.Error {
	if strings.HasPrefix(w, "-") && w != "-" {
		return cmdcore.UnknownFlag(w).WithHint("mash key --help")
	}
	return cmdcore.UnknownWord("command", w).WithHint("mash key --help")
}

// verbHint is the help of the first command among args (`mash status --help`), else of mash. The value of a global
// option is not a command, and global options may stand between `key` and `create`.
func verbHint(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case globalTakesValue(a):
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case a == "key":
			j := i + 1
			for j < len(args) && strings.HasPrefix(args[j], "-") {
				if globalTakesValue(args[j]) && j+1 < len(args) && !strings.HasPrefix(args[j+1], "-") {
					j++
				}
				j++
			}
			if j < len(args) && args[j] == "create" {
				return "mash key create --help"
			}
			return "mash key --help"
		case commandVerb(a) || helpTopic[a] || a == "version":
			return "mash " + a + " --help"
		}
	}
	return "mash --help"
}

// globalTakesValue reports a global option whose value is the next argument.
func globalTakesValue(a string) bool {
	return a == "--endpoint" || a == "--creds" || a == "--server" || a == "--ca" || a == "--config-dir"
}
