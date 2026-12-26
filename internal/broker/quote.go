package broker

import (
	"strings"

	"github.com/vinhyard/bulkhead/internal/workspace"
)

// Mark starts every line whose words are not Bulkhead's. None of its own does.
const Mark = "| "

// Width is how many columns a line with the guest's words may take. A terminal
// breaks a longer one by itself, and the rest would stand there without a mark. This
// leaves room for a date before it on the usual 80 columns.
const Width = 62

// Quote makes text that Bulkhead did not write safe to show: every line of it is
// marked, and whatever could move the cursor or hide is spelled out.
func Quote(text string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(strings.Trim(text, "\n"), "\n") {
		for _, part := range Wrap(line, Width-len(Mark)) {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(strings.TrimRight(Mark+part, " "))
		}
	}
	return b.String()
}

// Wrap breaks one line into printable parts of at most width columns, after a space
// if there is one in the second half.
func Wrap(line string, width int) []string {
	rest := []rune(strings.ReplaceAll(workspace.Printable([]byte(line)), "\t", "    "))
	var parts []string
	for {
		end, space, taken := 0, 0, 0
		for end < len(rest) && taken+columns(rest[end]) <= width {
			taken += columns(rest[end])
			end++
			if rest[end-1] == ' ' && taken > width/2 {
				space = end
			}
		}
		if end == len(rest) {
			return append(parts, string(rest))
		}
		if space > 0 {
			end = space
		}
		parts = append(parts, string(rest[:end]))
		rest = rest[end:]
	}
}

// columns is the most a terminal may give to a letter. From here on many are wide,
// and counting a narrow one twice only breaks a line early.
func columns(r rune) int {
	if r >= 0x1100 {
		return 2
	}
	return 1
}
