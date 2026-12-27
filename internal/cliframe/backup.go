package cliframe

import (
	"fmt"
	"io"

	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/echo"
)

// NoteBackup says on w (stderr) that the file at path was saved as bak (decision 330): on one line, or, when that
// passes 80 columns, with each path on a line of its own.
func NoteBackup(w io.Writer, path, bak string) {
	path, bak = echo.Path(path), echo.Path(bak)
	line := "backed up " + path + " to " + bak
	if cellwidth.String(line) > FoldWidth {
		line = "backed up\n  " + path + "\n  to\n  " + bak
	}
	fmt.Fprintln(w, line)
}
