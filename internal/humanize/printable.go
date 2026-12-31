package humanize

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Printable escapes the control characters and invalid UTF-8 in a name read off
// a medium, the way Go spells them in a string. Printed as they are, they could
// move the cursor, change the terminal's settings or break a table's columns.
func Printable(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if unicode.IsControl(r) || r == utf8.RuneError && n == 1 {
			q := strconv.Quote(s[i : i+n])
			b.WriteString(q[1 : len(q)-1])
		} else {
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}
