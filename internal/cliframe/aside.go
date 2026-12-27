package cliframe

import (
	"fmt"
	"os"
	"strings"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/echo"
)

// ShellQuote is s as one word of a shell command: s itself when nothing in it is special, else in single quotes.
func ShellQuote(s string) string {
	if s != "" && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_./:@%+=,-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ShellWord is value as one word of a shell command, or placeholder when it is empty or must not be shown.
func ShellWord(value, placeholder string) string {
	v := config.Escape(value)                       // not cut: the command is run again as printed
	if v == "" || v != value || echo.Path(v) != v { // an escaped value names something else
		return placeholder
	}
	return ShellQuote(v)
}

// MoveAside is the command that moves the file at path aside, to the first of path.old, path.old.1, path.old.2 and on
// that is free, then runs then when it is set. It never removes and never overwrites (mv -n).
func MoveAside(path, then string) string {
	if strings.HasPrefix(path, "-") {
		path = "./" + path // or mv would read it as a flag
	}
	aside := path + ".old"
	for n := 1; ; n++ {
		if _, err := os.Lstat(aside); err != nil {
			break
		}
		aside = fmt.Sprintf("%s.old.%d", path, n)
	}
	cmd := "mv -n " + ShellWord(path, "PATH") + " " + ShellWord(aside, "PATH.old")
	if then != "" {
		cmd += " && " + then
	}
	return cmd
}
