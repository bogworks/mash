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

// verbHint is the help of the first command among args (`mash status --help`), else of mash.
func verbHint(args []string) string {
	for _, a := range args {
		if commandVerb(a) || a == "key" || a == "serve" || a == "hook" || a == "version" {
			return "mash " + a + " --help"
		}
	}
	return "mash --help"
}
